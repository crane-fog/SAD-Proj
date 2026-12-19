package api

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"simple-ops/internal/infra"
	"simple-ops/internal/memory"
	"simple-ops/internal/openapi"
	"simple-ops/internal/platform"
	"simple-ops/internal/recon"
)

//go:embed all:static
var web embed.FS

func answer(c *gin.Context, data any, err error) {
	code := 200
	if err != nil {
		var f *platform.Fault
		if errors.As(err, &f) {
			code = f.Code
			d := gin.H{"message": f.Message}
			if f.Issues != nil {
				d["issues"] = f.Issues
			}
			data = d
		} else {
			code = 500
			data = gin.H{"message": "操作暂时无法完成，请检查服务状态后刷新"}
			slog.Error("API error", "route", c.FullPath(), "error", err)
		}
	}
	c.JSON(http.StatusOK, gin.H{"code": code, "data": data})
}

func validID(v string) bool { return len(v) == 36 && uuid.Validate(v) == nil }
func decode[T any](c *gin.Context) (T, error) {
	var req T
	if c.ContentType() != "application/json" {
		return req, platform.Bad("请使用 application/json")
	}
	b, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
	if err != nil {
		return req, platform.Bad("请求过大或不完整")
	}
	var obj map[string]any
	if json.Unmarshal(b, &obj) != nil || obj == nil || json.Unmarshal(b, &req) != nil {
		return req, platform.Bad("请求字段缺失或格式不正确")
	}
	for k, v := range obj {
		if v == nil {
			return req, platform.Bad("字段不可为空值：" + k)
		}
		if strings.HasSuffix(k, "_id") {
			if id, ok := v.(string); !ok || !validID(id) {
				return req, platform.Bad("标识格式错误：" + k)
			}
		}
		if k == "version" || strings.HasSuffix(k, "_version") {
			if n, ok := v.(float64); !ok || n < 1 {
				return req, platform.Bad("版本必须是正整数")
			}
		}
	}
	return req, nil
}

func write[T any](fn func(context.Context, string, T) (any, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		req, err := decode[T](c)
		if err != nil {
			answer(c, nil, err)
			return
		}
		data, err := fn(c.Request.Context(), c.MustGet("user").(openapi.SessionUser).UserId, req)
		answer(c, data, err)
	}
}
func read(fn func(context.Context) (any, error)) gin.HandlerFunc {
	return func(c *gin.Context) { data, err := fn(c.Request.Context()); answer(c, data, err) }
}
func byID(field string, fn func(context.Context, string) (any, error), optional ...bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Query(field)
		if !validID(id) && !(id == "" && len(optional) > 0 && optional[0]) {
			answer(c, nil, platform.Bad("请提供有效的 "+field))
			return
		}
		data, err := fn(c.Request.Context(), id)
		answer(c, data, err)
	}
}
func history(fn func(context.Context, url.Values) (any, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, err := url.ParseQuery(c.Request.URL.RawQuery)
		if err != nil || !validID(q.Get("manifest_id")) {
			answer(c, nil, platform.Bad("请提供有效的基线标识和查询参数"))
			return
		}
		data, err := fn(c.Request.Context(), q)
		answer(c, data, err)
	}
}
func cookie(c *gin.Context, value string, ttl int) {
	http.SetCookie(c.Writer, &http.Cookie{Name: "session_id", Value: value, Path: "/api/v1", MaxAge: ttl, HttpOnly: true, Secure: c.Request.TLS != nil, SameSite: http.SameSiteLaxMode})
}

func New(s *recon.Service, m *memory.Service) *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	engine := gin.New()
	_ = engine.SetTrustedProxies(nil)
	engine.Use(func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Referrer-Policy", "no-referrer")
		c.Header("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; object-src 'none'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; base-uri 'self'")
		defer func() {
			if recover() != nil {
				slog.Error("HTTP handler panic", "route", c.FullPath())
				c.Abort()
				if !c.Writer.Written() {
					answer(c, nil, errors.New("internal error"))
				}
			}
		}()
		c.Next()
	})
	engine.GET("/metrics", func(c *gin.Context) {
		body, e := s.Metrics(c.Request.Context())
		if e != nil {
			c.Status(503)
			return
		}
		c.Data(200, "application/openmetrics-text; version=1.0.0; charset=utf-8", []byte(body))
	})
	g := engine.Group("/api/v1", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if c.GetHeader("Sec-Fetch-Site") == "cross-site" && c.Request.Method != "GET" {
			c.Abort()
			answer(c, nil, platform.Forbidden("拒绝跨站请求"))
			return
		}
		c.Next()
	})
	g.POST("/session", func(c *gin.Context) {
		req, e := decode[openapi.CreateSessionRequest](c)
		if e != nil {
			answer(c, nil, e)
			return
		}
		user, token, e := s.Login(c.Request.Context(), req)
		if e == nil {
			cookie(c, token, int(infra.SessionTTL/time.Second))
		}
		answer(c, user, e)
	})
	g.Use(func(c *gin.Context) {
		token, _ := c.Cookie("session_id")
		user, ok := s.Current(token)
		if !ok || user.Role != "Admin" {
			c.Abort()
			answer(c, nil, platform.Forbidden("会话已失效，请重新登录"))
			return
		}
		c.Set("user", user)
		c.Next()
	})
	g.GET("/session", func(c *gin.Context) { answer(c, c.MustGet("user"), nil) })
	g.DELETE("/session", func(c *gin.Context) {
		token, _ := c.Cookie("session_id")
		s.Logout(token)
		cookie(c, "", -1)
		answer(c, gin.H{}, nil)
	})
	g.GET("/nodes", byID("node_id", s.ListNodes, true))
	g.POST("/nodes", write(s.RegisterNode))
	g.GET("/nodes/detail", byID("node_id", s.NodeDetail))
	g.POST("/nodes/test", write(s.TestNode))
	g.POST("/nodes/remove", write(s.RemoveNode))
	g.GET("/manifests", byID("node_id", s.ListManifests, true))
	g.GET("/manifests/detail", byID("manifest_id", s.ManifestDetail))
	g.POST("/manifests/validate", write(s.ValidateManifest))
	g.POST("/manifests/save", write(s.SaveDraft))
	g.POST("/manifests/dry-run", write(s.DryRun))
	g.GET("/manifests/dry-run/result", byID("probe_id", s.DryRunResult))
	g.POST("/manifests/activate", write(s.Activate))
	g.GET("/manifests/activation", byID("request_id", s.Activation))
	g.POST("/manifests/pause", write(s.PauseManifest))
	g.POST("/manifests/resume", write(s.ResumeManifest))
	g.POST("/manifests/delete", write(s.DeleteManifest))
	g.GET("/manifests/probes", history(s.ListManifestProbes))
	g.GET("/manifests/probes/detail", byID("probe_id", s.ManifestProbeDetail))
	g.GET("/manifests/versions", history(s.ListManifestVersions))
	g.GET("/manifests/versions/detail", func(c *gin.Context) {
		id := c.Query("manifest_id")
		v, err := strconv.ParseInt(c.Query("version"), 10, 64)
		if err != nil || v < 1 || !validID(id) || len(c.QueryArray("version")) != 1 || len(c.QueryArray("manifest_id")) != 1 {
			answer(c, nil, platform.Bad("请指定有效的基线和版本号"))
			return
		}
		data, err := s.ManifestVersionDetail(c.Request.Context(), id, v)
		answer(c, data, err)
	})
	g.GET("/overview", read(s.Overview))
	g.GET("/incidents", func(c *gin.Context) {
		node, status := c.Query("node_id"), c.Query("status")
		if (node != "" && !validID(node)) || (status != "" && !openapi.IncidentStatus(status).IsValid()) {
			answer(c, nil, platform.Bad("无效的节点或故障状态"))
			return
		}
		data, err := s.ListIncidents(c.Request.Context(), node, status)
		answer(c, data, err)
	})
	g.GET("/incidents/detail", byID("incident_id", s.IncidentDetail))
	g.GET("/incidents/trace", byID("incident_id", s.Trace))
	g.POST("/incidents/rediagnose", write(s.Rediagnose))
	g.POST("/incidents/takeover", write(s.Takeover))
	g.POST("/incidents/resolve", write(s.Resolve))
	g.GET("/executions/detail", byID("execution_id", s.ExecutionDetail))
	g.GET("/executions/review", byID("execution_id", s.ReviewHistory))
	g.POST("/executions/review", write(s.SubmitReview))
	g.POST("/chat/messages", write(s.SendChat))
	g.GET("/chat/detail", byID("session_id", s.ChatDetail))
	g.GET("/plans/detail", byID("plan_id", s.PlanDetail))
	g.POST("/plans/approve", write(s.Approve))
	g.POST("/plans/reject", write(s.Reject))
	g.GET("/settings/model", read(s.Settings))
	g.PUT("/settings/model", write(s.SaveSettings))
	g.GET("/memories", func(c *gin.Context) {
		data, err := m.ListMemories(c.Request.Context(), strings.Join(c.QueryArray("keywords"), " "))
		answer(c, data, err)
	})
	g.GET("/memories/detail", byID("memory_id", m.MemoryDetail))
	g.GET("/memories/drafts", read(m.Drafts))
	g.POST("/memories/confirm", write(m.Confirm))
	g.POST("/memories/discard", write(m.Discard))
	g.POST("/memories/edit", write(m.Edit))
	g.POST("/memories/archive", write(m.Archive))

	site, _ := fs.Sub(web, "static")
	assets := http.FileServer(http.FS(site))
	engine.NoRoute(func(c *gin.Context) {
		path := c.Request.URL.Path
		if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead || strings.HasPrefix(path, "/api/") || path == "/i" {
			c.Status(404)
			return
		}
		if strings.HasPrefix(path, "/assets/") || strings.Contains(path, ".") {
			assets.ServeHTTP(c.Writer, c.Request)
			return
		}
		page, err := fs.ReadFile(site, "index.html")
		if err != nil {
			c.String(503, "Build the Vue application first")
			return
		}
		c.Header("Cache-Control", "no-cache")
		c.Data(200, "text/html; charset=utf-8", page)
	})
	return engine
}
