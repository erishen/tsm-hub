// Package api 暴露 HTTP 接口：OpenAI 兼容代理（/v1/*）、管理 REST（/api/admin/*）与前端。
package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/erishen/tsm-hub/internal/a2a"
	"github.com/erishen/tsm-hub/internal/audit"
	"github.com/erishen/tsm-hub/internal/auth"
	"github.com/erishen/tsm-hub/internal/proxy"
	"github.com/erishen/tsm-hub/internal/quota"
	"github.com/erishen/tsm-hub/internal/router"
	"github.com/erishen/tsm-hub/internal/skills"
	"github.com/erishen/tsm-hub/internal/store"
	"github.com/erishen/tsm-hub/internal/web"
)

// Server 聚合所有依赖并注册路由。
type Server struct {
	store   *store.Store
	rec     *quota.Recorder
	limiter *quota.Limiter
	router  *router.Router
	health  *router.Tracker
	proxy   *proxy.Proxy
	sess    *auth.Session
	logger  *slog.Logger
	skills  *skills.Library
	audit   *audit.Store

	mu           sync.RWMutex
	startAt      time.Time
	requests     int64
	statusCounts map[string]int64 // "200" / "401" ... -> 计数（/metrics）
	denyCounts   map[string]int64 // 配额拒绝原因 -> 计数（/metrics）
	adminHandler http.Handler

	// HTTP 耗时直方图（独立锁，避免与 mu 竞争）；route/method 标签白名单见 http_duration.go。
	// durations 带 flow=stream|buffered 维度，firstBytes 只记流式请求的首次 Flush 耗时。
	durations  *requestDurations
	firstBytes *requestDurations

	// a2a 是可选的 A2A/peer 面（未配凭据时为 nil，整面不挂载）。
	a2a *a2a.Server

	// noWeb 为 true 时不挂载内嵌 Angular 控制台（网关只提供 API）。
	noWeb bool

	loginMu    sync.Mutex
	loginFails map[string]loginFail // ip -> 失败登录状态（暴力尝试防护）

	revealMu  sync.Mutex
	revealMap map[string]keyReveal // keyID -> 新建 key 明文（2 分钟窗口可补看）
}

// Options 构造 Server 的参数。
type Options struct {
	Store   *store.Store
	Rec     *quota.Recorder
	Limiter *quota.Limiter
	Router  *router.Router
	Health  *router.Tracker
	Proxy   *proxy.Proxy
	Skills  *skills.Library
	Logger  *slog.Logger
	// NoWeb 不伺服内嵌 Angular 管理控制台：网关只暴露 /v1/*、/api/admin/*、
	// /healthz、/metrics、/a2a、/peer/*。UI 由外部控制台（如 tsmhub-lume）承担。
	NoWeb bool
}

// New 创建 Server。
func New(o Options) *Server {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	s := &Server{
		store:        o.Store,
		rec:          o.Rec,
		limiter:      o.Limiter,
		router:       o.Router,
		health:       o.Health,
		proxy:        o.Proxy,
		sess:         auth.NewSession(12 * time.Hour),
		logger:       o.Logger,
		skills:       o.Skills,
		noWeb:        o.NoWeb,
		startAt:      time.Now(),
		statusCounts: map[string]int64{},
		denyCounts:   map[string]int64{},
		durations:    newRequestDurations(),
		firstBytes:   newFirstByteDurations(),

		loginFails: map[string]loginFail{},
		revealMap:  map[string]keyReveal{},
	}
	// 初始化审计日志（data/audit.db），保留天数从 settings 读取，默认 90 天
	retentionDays := 90
	if o.Store != nil && o.Store.Settings().AuditRetentionDays > 0 {
		retentionDays = o.Store.Settings().AuditRetentionDays
	}
	if auditStore, err := audit.Open(o.Store.DataDir(), retentionDays); err != nil {
		log.Printf("[audit] init failed, audit logging disabled: %v", err)
	} else {
		s.audit = auditStore
	}
	s.adminHandler = s.adminMux()
	s.a2a = s.newA2AServer()
	return s
}

// newA2AServer 组装 A2A 面。
//
// 凭据来源与 Lume 侧一致（纯 env / .env）：
//   - TSM_HUB_PEER_NAME     本节点名（默认 "tsm-hub"）
//   - TSM_HUB_PEER_ROOT     按节点派生密钥模式（与 Lume 的 PEER_ROOT 同值）
//   - TSM_HUB_PEER_SHARED   共享密钥模式（Lume 的 PEER_SHARED）
//   - TSM_HUB_PEER_REGISTRY 节点注册表文件（Lume 的 .data/peers-identity.json）
//   - TSM_HUB_PEER_SKEW     时间窗（默认 120s）
//
// Root/Shared 都未配时 peer 签名面**关闭**（fail-closed），但 A2A 标准面
// （Agent Card + /a2a）仍然挂载 —— 与 Lume 侧行为一致：A2A 是公开发现面，
// peer 私有通道才需要凭据。
func (s *Server) newA2AServer() *a2a.Server {
	name := "tsm-hub"
	if v := os.Getenv("TSM_HUB_PEER_NAME"); v != "" {
		name = v
	} else if v := os.Getenv("PEER_NAME"); v != "" {
		name = v
	}
	root := envFirst("TSM_HUB_PEER_ROOT", "PEER_ROOT")
	shared := envFirst("TSM_HUB_PEER_SHARED", "PEER_SHARED")
	registry := ""
	if v := envFirst("TSM_HUB_PEER_REGISTRY", "PEER_REGISTRY"); v != "" {
		registry = v
	} else if s.store != nil {
		// 缺省用数据目录下的 peers-identity.json（与 Lume 节点同路径惯例），
		// 这样两侧可以用**同一份文件**互相当对端注册表。
		registry = s.store.DataDir() + "/peers-identity.json"
	}
	skew := 120
	if v := envFirst("TSM_HUB_PEER_SKEW", "PEER_SKEW_SECS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			skew = n
		}
	}

	var peer *a2a.Peer
	if root != "" || shared != "" {
		peer = a2a.New(name, shared, root, registry, skew)
	}

	baseDir := ""
	if s.store != nil {
		baseDir = s.store.DataDir()
	}
	tasks := a2a.NewTaskStore(baseDir, name)
	deps := a2a.Deps{
		Store:  s.store,
		Health: s.health,
		Rec:    s.rec,
		Proxy:  s.proxy,
		Skills: s.skills,
		Tasks:  tasks,
		Uptime: func() time.Duration { return time.Since(s.startAt) },
	}
	caps := a2a.NewCapabilities()
	a2a.RegisterTSMCapabilities(caps, deps)

	srv := &a2a.Server{Node: name, Caps: caps, Tasks: tasks, PEER: peer,
		Uptime: func() time.Duration { return time.Since(s.startAt) }}
	return srv
}

// envFirst 取第一个非空的环境变量。
func envFirst(keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}

// Handler 返回根路由，最外层包 panic 兜底 + 请求 ID 中间件。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/metrics", s.handleMetrics)

	// OpenAI 兼容代理。
	mux.HandleFunc("/v1/", s.withLogging(s.handleOpenAI))
	mux.HandleFunc("/v1", s.withLogging(s.handleOpenAI))

	// 管理 API。
	mux.HandleFunc("/api/admin/login", s.withLogging(s.handleAdminLogin))
	mux.Handle("/api/admin/", s.withLogging(s.adminHandler.ServeHTTP))

	// A2A 标准面 + peer 签名面（未配凭据时 peer 面 fail-closed 返回统一错误）。
	// Agent Card 按规范公开未认证（先发现再认证）；/a2a 与 peer 端点的
	// 保护靠 HMAC 签名（peer）与 capability 白名单（a2a，全部只读）。
	if s.a2a != nil {
		mux.HandleFunc("/.well-known/agent-card.json", s.a2a.HandleAgentCard)
		mux.HandleFunc("/a2a", s.withLogging(s.a2a.HandleA2A))
		mux.HandleFunc("/peer/health", s.a2a.HandlePeerHealth)
		mux.HandleFunc("/peer/tools", s.a2a.HandlePeerTools)
		mux.HandleFunc("/peer/invoke", s.a2a.HandlePeerInvoke)
		mux.HandleFunc("/peer/relay", s.a2a.HandlePeerRelay)
	}

	// 前端：默认伺服内嵌 Angular 控制台；-no-web 时不挂载（网关只提供 API，
	// UI 由外部控制台如 tsmhub-lume 承担）。网关核心路由（/v1/*、/api/admin/*、
	// /healthz、/metrics、/a2a、/peer/*）不受影响，始终注册。
	if s.noWeb {
		s.logger.Info("embedded admin console disabled (-no-web); serving gateway API only")
		mux.HandleFunc("/", s.rootFallback)
	} else if webHandler, err := web.Handler(); err == nil {
		mux.Handle("/", webHandler)
	} else {
		s.logger.Warn("web assets unavailable", "err", err)
		mux.HandleFunc("/", s.rootFallback)
	}
	handler := s.withRecovery(mux)
	// CORS 中间件（仅在配置启用时生效）
	if s.store != nil && s.store.Settings().CORS.Enabled {
		handler = newCORSMiddleware(s.store.Settings().CORS).Wrap(handler)
	}
	return handler
}

// rootFallback 在控制台产物不可用或 -no-web 已禁用时兜底根路径：返回服务元信息，
// 其余路径一律 404。网关核心端点（/v1/*、/api/admin/* 等）由上方 mux 注册，不受影响。
func (s *Server) rootFallback(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" {
		writeJSON(w, http.StatusOK, map[string]any{
			"service": "tsm-hub",
			"docs":    "/api/admin/overview (需要管理口令)",
		})
		return
	}
	http.NotFound(w, r)
}

// ---------- 中间件 ----------

// ctxKey 是上下文键的唯一类型，避免与其他包/库的键冲突。
type ctxKey int

const reqIDKey ctxKey = iota

// requestID 生成短随机十六进制请求 ID，用于日志、响应头与错误响应关联。
func requestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("r%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// withRecovery 包裹整个 mux：给每个请求生成 X-Request-ID 并兜底 panic。
// 若 panic 时尚未写出响应头（非流式），回 500 JSON 并带上 request_id；
// 若已写出（如 SSE 流中途），无法改状态码，只记录错误与堆栈。
func (s *Server) withRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := requestID()
		r = r.WithContext(context.WithValue(r.Context(), reqIDKey, id))
		w.Header().Set("X-Request-ID", id)
		g := &panicGuard{ResponseWriter: w}
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("panic recovered",
					"request_id", id,
					"method", r.Method,
					"path", r.URL.Path,
					"panic", fmt.Sprintf("%v", rec),
					"stack", string(debug.Stack()),
				)
				if !g.wroteHeader {
					writeJSON(g, http.StatusInternalServerError, map[string]any{
						"error": map[string]any{
							"message":    "internal server error",
							"type":       "internal_error",
							"code":       "internal_error",
							"request_id": id,
						},
					})
				}
			}
		}()
		next.ServeHTTP(g, r)
	})
}

// panicGuard 记录是否已写出响应头，panic 兜底时据此决定能否回 500。
type panicGuard struct {
	http.ResponseWriter
	wroteHeader bool
}

func (g *panicGuard) WriteHeader(code int) {
	g.wroteHeader = true
	g.ResponseWriter.WriteHeader(code)
}

func (g *panicGuard) Write(b []byte) (int, error) {
	if !g.wroteHeader {
		g.wroteHeader = true
	}
	return g.ResponseWriter.Write(b)
}

// Flush 透传给底层，保证 SSE 不被中间件缓冲。
func (g *panicGuard) Flush() {
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *Server) withLogging(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next(rec, r)
		elapsed := time.Since(start)
		s.mu.Lock()
		s.requests++
		s.statusCounts[fmt.Sprintf("%d", rec.code)]++
		s.mu.Unlock()
		route, method := metricRoute(r.URL.Path), metricMethod(r.Method)
		// 复用同一次 elapsed：直方图只按白名单枚举的 route/method/flow 聚合，
		// 原始 URL（含 query / 技能名 / session id）绝不进标签。
		// SSE 会在 WriteHeader 后立刻 Flush，长连接耗时可能达数分钟；
		// 用 flow 把它们与一次性响应分开，p95 才不会被流式请求整体拉高。
		flow := flowBuffered
		if !rec.firstByteAt.IsZero() {
			flow = flowStream
			// 首次 Flush 的时间点在 next() 内部记录，相对 start 即首字节耗时。
			s.firstBytes.observe(route, method, flow, rec.firstByteAt.Sub(start))
		}
		s.durations.observe(route, method, flow, elapsed)
		id, _ := r.Context().Value(reqIDKey).(string)
		s.logger.Info("request",
			"request_id", id,
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.code,
			"ms", elapsed.Milliseconds(),
		)
	}
}

type statusRecorder struct {
	http.ResponseWriter
	code int
	// firstByteAt 是首次 Flush 的时间；零值表示本请求从未 Flush（非流式）。
	// 只在 withLogging 这一个 goroutine 里读写，无需加锁。
	firstByteAt time.Time
}

func (sr *statusRecorder) WriteHeader(code int) { sr.code = code; sr.ResponseWriter.WriteHeader(code) }

// Flush 透传给底层，保证 SSE 不被中间件缓冲；顺带记下首次刷出字节的时刻。
// 流式代理（proxy.streamResponse / agent 循环）都经 w.(http.Flusher) 调到这里，
// 因此不需要在业务代码里新增任何埋点。
func (sr *statusRecorder) Flush() {
	if sr.firstByteAt.IsZero() {
		sr.firstByteAt = time.Now()
	}
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	up := int64(time.Since(s.startAt).Seconds())
	reqs := s.requests
	s.mu.RUnlock()

	// liveness 语义：进程活着就 200；上游是否健康单独用 degraded + providers 表达，
	// 供监控区分「网关挂了」与「某个上游被摘除」两种告警级别。
	providers := []router.ProviderHealth(nil)
	degraded := false
	if s.health != nil {
		providers = s.health.Snapshot()
		for _, p := range providers {
			if !p.Healthy {
				degraded = true
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    "ok",
		"degraded":  degraded,
		"uptime_s":  up,
		"requests":  reqs,
		"providers": providers,
	})
}

// ---------- OpenAI 兼容入口 ----------

// handleClientSkills 实现 GET /v1/skills（清单）与 GET /v1/skills/{name}（全文），
// 使用与 chat 相同的自制 key 鉴权。技能库未配置时返回空列表/404。
func (s *Server) handleClientSkills(w http.ResponseWriter, r *http.Request, key store.APIKey) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/skills")
	rest = strings.Trim(rest, "/")
	if rest == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"dir":    s.skillsDir(),
			"skills": s.skillsList(),
		})
		return
	}
	if strings.Contains(rest, "/") {
		writeError(w, http.StatusNotFound, "not_found", "skill not found")
		return
	}
	if s.skills == nil {
		writeError(w, http.StatusNotFound, "not_found", "skills library not configured")
		return
	}
	d, ok := s.skills.Get(rest)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "skill not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object":      "skill",
		"name":        d.Name,
		"description": d.Description,
		"has_scripts": d.HasScripts,
		"scripts":     d.Scripts,
		"body":        d.Body,
		"raw":         d.Raw,
		"updated":     d.Updated,
	})
}

// handleClientInvokeTool 实现 POST /v1/tools/invoke：执行网关工具池中的一个工具并返回结果文本。
// 与 /api/admin/tools/invoke 的区别是使用客户端 key 鉴权，且记忆命名空间用 key.ID 而非 admin。
func (s *Server) handleClientInvokeTool(w http.ResponseWriter, r *http.Request, key store.APIKey) {
	var req struct {
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid json: "+err.Error())
		return
	}
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "tool name required")
		return
	}
	if req.Args == nil {
		req.Args = map[string]any{}
	}
	result := s.proxy.InvokeToolFor(key.ID, req.Name, req.Args)
	writeJSON(w, http.StatusOK, map[string]any{"result": result})
}

func (s *Server) skillsDir() string {
	if s.skills == nil {
		return ""
	}
	return s.skills.Dir()
}

// mcpsPublicView 返回 MCP server 的只读视图（不含 command/env/url 等敏感配置）。
func (s *Server) mcpsPublicView() []map[string]any {
	cfg := s.store.Settings().Mcps
	names := make([]string, 0, len(cfg))
	for n := range cfg {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]map[string]any, 0, len(names))
	for _, name := range names {
		st := s.proxy.MCPStatuses()[name]
		out = append(out, map[string]any{
			"name":      name,
			"transport": cfg[name].Transport,
			"connected": st.Connected,
			"tools":     st.Tools,
		})
	}
	return out
}

func (s *Server) skillsList() []skills.Summary {
	if s.skills == nil {
		return nil
	}
	return s.skills.List()
}

func (s *Server) handleOpenAI(w http.ResponseWriter, r *http.Request) {
	// 入口必打：任何 /v1 请求（含被后续拒绝的）都会在这里记录，便于定位 4xx 来源。
	keyPfx := auth.Extract(r.Header.Get("Authorization"))
	if keyPfx == "" {
		keyPfx = auth.Extract(r.Header.Get("X-Api-Key"))
	}
	if len(keyPfx) > 12 {
		keyPfx = keyPfx[:12]
	}
	s.logger.Info("openai req", "path", r.URL.Path, "key", keyPfx)
	// 客户端容错：个别客户端（如 lume-talentlens 的周期性能力探测）把能力段
	// 拼到 chat 路径之后——GET /v1/chat/completions/tools|mcps|skills|models。
	// GET 在这些路径上没有 chat 语义：原样透传会被上游回 404/405，既拿不到
	// 能力目录又白烧 failover 链路。这里把 GET 归一到正式能力端点，由下面
	// 的既有 handler 直接返回目录（POST 仍按 chat 请求处理，见
	// normalizeInferencePath）。
	if r.Method == http.MethodGet {
		const capPfx = "/v1/chat/completions/"
		if strings.HasPrefix(r.URL.Path, capPfx) {
			switch {
			case r.URL.Path == capPfx+"tools" || strings.HasPrefix(r.URL.Path, capPfx+"tools/"):
				r.URL.Path = "/v1/tools" + r.URL.Path[len(capPfx+"tools"):]
			case r.URL.Path == capPfx+"mcps" || strings.HasPrefix(r.URL.Path, capPfx+"mcps/"):
				r.URL.Path = "/v1/mcps" + r.URL.Path[len(capPfx+"mcps"):]
			case strings.HasPrefix(r.URL.Path, capPfx+"skills"):
				r.URL.Path = "/v1/skills" + r.URL.Path[len(capPfx+"skills"):]
			case r.URL.Path == capPfx+"models" || strings.HasPrefix(r.URL.Path, capPfx+"models/"):
				r.URL.Path = "/v1/models" + r.URL.Path[len(capPfx+"models"):]
			}
		}
	}
	// chat 入口只接受 POST。归一化后仍落在纯 chat 路径的非 POST 请求
	//（GET/HEAD/PUT…）本地直接 405：chat 语义上这些方法无意义，透传
	// 上游也只会换来一个 405，平白消耗一次路由 + 上游调用 + failover。
	// OPTIONS 预检由 CORS 中间件先行处理，到不了这里。
	if r.Method != http.MethodPost && normalizeInferencePath(r.URL.Path) == "/v1/chat/completions" {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed",
			"chat completions accepts POST only; capability catalogs live at /v1/tools, /v1/mcps, /v1/skills, /v1/models")
		return
	}
	if r.URL.Path == "/v1/models" && r.Method == http.MethodGet {
		s.requireKey(w, r, func(w http.ResponseWriter, r *http.Request, key store.APIKey) {
			s.handleModels(w, r, key)
		})
		return
	}
	// 客户端技能库：任意自制 key 可 GET 网关挂载的技能清单/单个技能全文。
	// 这是"网关有技能"的可编程入口——使用方无需在本地扫描技能目录，
	// 直接问网关要技能（与注入 system prompt 互补：注入给模型，这里给程序）。
	if strings.HasPrefix(r.URL.Path, "/v1/skills") && r.Method == http.MethodGet {
		s.requireKey(w, r, func(w http.ResponseWriter, r *http.Request, key store.APIKey) {
			s.handleClientSkills(w, r, key)
		})
		return
	}
	// 客户端工具池：任意自制 key 可 GET 网关工具目录（内置 + 条件 + MCP）。
	// 使用方拿到 tools 后可直接声明给客户端模型，或用来了解网关能执行什么。
	if r.URL.Path == "/v1/tools" && r.Method == http.MethodGet {
		s.requireKey(w, r, func(w http.ResponseWriter, r *http.Request, key store.APIKey) {
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "tools": s.proxy.ToolCatalog()})
		})
		return
	}
	// 客户端工具调用：任意自制 key 可 POST /v1/tools/invoke 直接执行网关工具池中的工具
	// （内置 + 条件 + MCP），拿到结果文本。供自带 Agent 循环的客户端（如 agent-httpd）
	// 把网关能力当作本地工具逐个调用；remember/recall 按 key.ID 隔离命名空间。
	if r.URL.Path == "/v1/tools/invoke" && r.Method == http.MethodPost {
		s.requireKey(w, r, func(w http.ResponseWriter, r *http.Request, key store.APIKey) {
			s.handleClientInvokeTool(w, r, key)
		})
		return
	}
	// 客户端 MCP 清单：任意自制 key 可 GET 网关挂载的 MCP server（名称/状态/工具）。
	// 只读视图，不暴露 command/env/url 等敏感配置字段。
	if r.URL.Path == "/v1/mcps" && r.Method == http.MethodGet {
		s.requireKey(w, r, func(w http.ResponseWriter, r *http.Request, key store.APIKey) {
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "mcps": s.mcpsPublicView()})
		})
		return
	}

	key, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	if allowed, reason := s.limiter.Check(key); !allowed {
		code := "quota_exceeded"
		if reason != nil {
			code = reason.Code
		}
		status := http.StatusTooManyRequests
		if code == "quota_exhausted" || code == "daily_quota_exhausted" {
			status = http.StatusPaymentRequired
		}
		msg := "quota exceeded"
		if reason != nil {
			msg = reason.Message
		}
		s.mu.Lock()
		s.denyCounts[code]++
		s.mu.Unlock()
		s.logger.Warn("request denied", "key", key.Prefix, "reason", msg)
		writeError(w, status, code, msg)
		return
	}

	// 额度告警：接近上限（≥80%）时提示一次，用于成本管控。
	if kind, used, limit, hit := s.limiter.CheckWarn(key); hit {
		s.logger.Warn("key near quota limit",
			"key", key.Prefix, "kind", kind,
			"used", used, "limit", limit)
	}

	// 多读 1 字节以检测超限，超限直接 413，而不是截断后报误导性的解析错误。
	max := s.store.Settings().MaxBodyBytes
	body, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "cannot read request body")
		return
	}
	if int64(len(body)) > max {
		writeError(w, http.StatusRequestEntityTooLarge, "request_too_large",
			fmt.Sprintf("request body exceeds %d bytes", max))
		return
	}
	path := normalizeInferencePath(r.URL.Path)
	// 技能注入：key 配置了 inject_skills 时，把技能库文本注入 chat 请求的
	// system prompt（只对 chat/completions 生效）。tsm-hub 由此成为
	// "带技能的路由网关"——任意 OpenAI 兼容客户端走这里都能感知技能库。
	if key.InjectSkills != "" && path == "/v1/chat/completions" && s.skills != nil {
		if inj := s.skills.Render(key.InjectSkills); inj != "" {
			if b2, err := injectSystemMessage(body, inj); err == nil {
				body = b2
			}
		}
	}
	s.proxy.Handle(w, r, key, path, body)
}

// normalizeInferencePath 归一化推理入口路径。OpenAI 兼容面只暴露一个推理
// 路径 /v1/chat/completions；个别客户端会在其后误拼子路径（/tools、/mcps、
// /skills 等），原样转发会被上游回 404 "Invalid URL (GET /v1/chat/completions/tools)"。
// 这里统一归位（/v1 的 shortcut 也一并处理）。
func normalizeInferencePath(path string) string {
	if path == "/v1" {
		return "/v1/chat/completions"
	}
	if strings.HasPrefix(path, "/v1/chat/completions/") {
		return "/v1/chat/completions"
	}
	return path
}

// injectSystemMessage 把 content 作为 system 消息插入 chat body 的 messages 头部。
// 非 JSON / 无 messages 时原样返回（不注入，交给上游报错）。
func injectSystemMessage(body []byte, content string) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	raw, has := m["messages"]
	if !has {
		return body, nil
	}
	var msgs []json.RawMessage
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return nil, err
	}
	sys, err := json.Marshal(map[string]string{"role": "system", "content": content})
	if err != nil {
		return nil, err
	}
	msgs = append([]json.RawMessage{sys}, msgs...)
	enc, err := json.Marshal(msgs)
	if err != nil {
		return nil, err
	}
	m["messages"] = enc
	return json.Marshal(m)
}

// authenticate 校验自制 Key，成功返回 Key 记录。
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (store.APIKey, bool) {
	// Lume 已成为入口鉴权权威：识别来自 Lume 的内部请求，跳过 per-key 校验。
	// tsm-hub 继续负责路由 / 协议适配 / 能力执行与用量归因（合成 key 的 ID）。
	// 必须 BillingAuthority=lume 且密钥非空才生效（config.json 热重载，可秒级回滚）。
	st := s.store.Settings()
	if st.BillingAuthority == "lume" && st.LumeInternalSecret != "" {
		if provided := r.Header.Get("X-Lume-Internal"); provided != "" &&
			auth.ConstantTimeEqual(provided, st.LumeInternalSecret) {
			return store.APIKey{
				ID:      "lume-internal",
				Name:    "Lume gateway",
				Prefix:  auth.Prefix,
				Enabled: true,
				// Models/Quota 留零值 = 不限制；AgentDisabled 留 false = 保持
				// 原有 agent 能力行为，避免切换引入功能回归。
			}, true
		}
	}

	raw := auth.Extract(r.Header.Get("Authorization"))
	if raw == "" {
		raw = auth.Extract(r.Header.Get("X-Api-Key"))
	}
	if raw == "" {
		writeError(w, http.StatusUnauthorized, "missing_key",
			"missing API key; send it as Authorization: Bearer sk-tr-…")
		return store.APIKey{}, false
	}
	if !strings.HasPrefix(raw, auth.Prefix) {
		writeError(w, http.StatusUnauthorized, "invalid_key",
			"invalid key format; expected prefix "+auth.Prefix)
		return store.APIKey{}, false
	}
	key, ok := s.store.LookupKeyHash(auth.Hash(raw))
	if !ok {
		writeError(w, http.StatusUnauthorized, "invalid_key", "unknown API key")
		return store.APIKey{}, false
	}
	if !key.Enabled {
		writeError(w, http.StatusUnauthorized, "key_disabled", "API key is disabled")
		return store.APIKey{}, false
	}
	if !key.ExpiresAt.IsZero() && time.Now().After(key.ExpiresAt) {
		writeError(w, http.StatusUnauthorized, "key_expired", "API key is expired")
		return store.APIKey{}, false
	}
	return key, true
}

// requireKey 是需要先鉴权再执行的小工具。
func (s *Server) requireKey(w http.ResponseWriter, r *http.Request, fn func(http.ResponseWriter, *http.Request, store.APIKey)) {
	key, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	fn(w, r, key)
}

// handleModels 聚合所有对外可用的模型名。
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request, key store.APIKey) {
	type modelItem struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
		Created int64  `json:"created"`
	}
	seen := map[string]bool{}
	items := make([]modelItem, 0, 16)
	add := func(id, owner string) {
		if id == "" || seen[id] {
			return
		}
		if len(key.Models) > 0 && !contains(key.Models, id) && !contains(key.Models, "*") {
			return
		}
		seen[id] = true
		items = append(items, modelItem{ID: id, Object: "model", OwnedBy: owner, Created: s.startAt.Unix()})
	}
	for _, rt := range s.store.ListRoutes() {
		add(rt.Model, "tsm-hub")
	}
	for _, p := range s.store.ListProviders() {
		if !p.Enabled {
			continue
		}
		for _, m := range p.Models {
			if m == "*" {
				continue
			}
			add(m, p.ID)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": items})
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// ---------- 通用输出 ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": code, "code": code},
	})
}
