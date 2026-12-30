package web

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	demodata "gcp-finops-agent/demo-data"
	"gcp-finops-agent/internal/agent"
	"gcp-finops-agent/internal/mcpserver"
	"gcp-finops-agent/internal/netguard"
	"gcp-finops-agent/internal/tools/artifacts"
	"gcp-finops-agent/internal/tools/costdata"
	"gcp-finops-agent/internal/tools/pricing"
	"gcp-finops-agent/internal/tools/uploads"
)

//go:embed templates/index.html
var templateFS embed.FS

const sessionCookieName = "gcp_finops_sid"

type Server struct {
	Version   string
	Config    agent.Config
	Runtime   *agent.Runtime // nil when LLM credentials are not configured yet
	InitErr   string
	Live      bool
	Uploads   *uploads.Store
	Artifacts *artifacts.Store
	tmpl      *template.Template
	mux       *http.ServeMux
}

func NewServer(version string, cfg agent.Config, rt *agent.Runtime, initErr error, uploadStore *uploads.Store, artifactStore *artifacts.Store, export *costdata.Export) (*Server, error) {
	if uploadStore == nil {
		uploadStore = uploads.NewStore()
	}
	if artifactStore == nil {
		artifactStore = artifacts.NewStore()
	}
	tmpl, err := template.ParseFS(templateFS, "templates/index.html")
	if err != nil {
		return nil, fmt.Errorf("parse web template: %w", err)
	}

	s := &Server{
		Version:   version,
		Config:    cfg,
		Runtime:   rt,
		Live:      export != nil,
		Uploads:   uploadStore,
		Artifacts: artifactStore,
		tmpl:      tmpl,
		mux:       http.NewServeMux(),
	}
	if initErr != nil {
		s.InitErr = initErr.Error()
	}
	s.routes(export)
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes(export *costdata.Export) {
	s.mux.HandleFunc("GET /{$}", s.handleIndex)
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /api/uploads", s.handleListUploads)
	uploading := newQuota(uploadsPerHour, uploadsBurst, 1)
	s.mux.HandleFunc("POST /api/uploads", uploading.limit(s.handleUpload))
	s.mux.HandleFunc("POST /api/demo/load", uploading.limit(s.handleLoadDemo))
	s.mux.HandleFunc("GET /api/artifacts/{id}", s.handleDownloadArtifact)
	s.mux.HandleFunc("POST /api/chat", newQuota(chatPerHour, chatBurst, chatAtOnce).limit(s.handleChat))

	var prices *pricing.Client
	if s.Runtime != nil {
		prices = s.Runtime.Pricing // one cache of price lists
	} else {
		prices = pricing.NewClient(s.Config.GCPBillingAPIKey)
	}
	mcpSrv := mcpserver.NewServer(s.Version, prices, export)
	s.mux.HandleFunc("/mcp", MCPHandler(mcpSrv).ServeHTTP)
}

// MCPHandler serves MCP over HTTP with the limits of one user.
func MCPHandler(srv *mcp.Server) http.Handler {
	return newQuota(mcpPerHour, mcpBurst, mcpAtOnce).limit(mcpserver.HTTPHandler(srv).ServeHTTP)
}

// ensureSessionID returns the session that owns files, reports and chat history. Behind IAP it also
// depends on the signed-in user, so another user's session ID opens nothing.
func (s *Server) ensureSessionID(w http.ResponseWriter, r *http.Request) string {
	sid := browserSessionID(w, r)
	user, ok := netguard.UserFrom(r.Context())
	if !ok {
		return sid
	}
	sum := sha256.Sum256([]byte(user.ID + "\x00" + sid))
	return hex.EncodeToString(sum[:])
}

// fileOwner is whose files count together in the memory limit.
func fileOwner(r *http.Request, sid string) string {
	return cmp.Or(caller(r), sid)
}

func browserSessionID(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(sessionCookieName); err == nil && len(c.Value) >= 12 {
		return c.Value
	}
	if hdr := strings.TrimSpace(r.Header.Get("X-Session-ID")); len(hdr) >= 8 {
		return hdr
	}
	sid := rand.Text()
	_, behindIAP := netguard.UserFrom(r.Context())
	http.SetCookie(w, &http.Cookie{
		Secure:   behindIAP, // IAP is always HTTPS; the local server is not
		Name:     sessionCookieName,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   86400,
	})
	return sid
}

type pageData struct {
	Version  string
	Provider string
	Model    string
	LLMReady bool
	Nonce    string
	Live     bool // a live billing export is configured
	InitErr  string
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	_ = s.ensureSessionID(w, r)
	nonce := rand.Text()
	// Only the page's own scripts run, even if hostile text gets past the Markdown renderer.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+nonce+"'; style-src 'unsafe-inline'; "+
		"img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.tmpl.Execute(w, pageData{
		Version:  s.Version,
		Provider: string(s.Config.Provider),
		Model:    s.Config.Model,
		LLMReady: s.Runtime != nil,
		Nonce:    nonce,
		Live:     s.Live,
		InitErr:  s.InitErr,
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    "ok",
		"version":   s.Version,
		"provider":  s.Config.Provider,
		"model":     s.Config.Model,
		"llm_ready": s.Runtime != nil,
		"time":      time.Now().UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleListUploads(w http.ResponseWriter, r *http.Request) {
	sid := s.ensureSessionID(w, r)
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": sid,
		"files":      s.Uploads.List(sid),
	})
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	sid := s.ensureSessionID(w, r)
	// A slow upload must not hold its place and memory forever.
	conn := http.NewResponseController(w)
	_ = conn.SetReadDeadline(time.Now().Add(uploadTime))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	r.Body = http.MaxBytesReader(w, r.Body, uploads.MaxUploadBytes+1<<20)
	if err := r.ParseMultipartForm(uploads.MaxUploadBytes); err != nil {
		writeError(w, http.StatusBadRequest, "invalid multipart upload: "+err.Error())
		return
	}
	// The server deletes the temporary files only of the request it made, and r can be a copy of it.
	defer r.MultipartForm.RemoveAll()
	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing form field 'file'")
		return
	}
	defer file.Close()

	raw, err := io.ReadAll(io.LimitReader(file, uploads.MaxUploadBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read upload: "+err.Error())
		return
	}

	ds, err := s.Uploads.AddFor(fileOwner(r, sid), sid, hdr.Filename, raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ds)
}

func (s *Server) handleLoadDemo(w http.ResponseWriter, r *http.Request) {
	sid := s.ensureSessionID(w, r)
	loaded := map[string]*uploads.Dataset{}
	for _, existing := range s.Uploads.List(sid) {
		loaded[existing.Filename] = existing
	}
	const monthly, daily = demodata.FocusSampleName, demodata.FocusDailySampleName
	for name, raw := range map[string][]byte{monthly: demodata.FocusSampleCSV, daily: demodata.FocusDailySampleCSV} {
		if loaded[name] != nil {
			continue
		}
		ds, err := s.Uploads.AddFor(fileOwner(r, sid), sid, name, raw)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		loaded[name] = ds
	}
	writeJSON(w, http.StatusOK, loaded[monthly])
}

func (s *Server) handleDownloadArtifact(w http.ResponseWriter, r *http.Request) {
	sid := s.ensureSessionID(w, r)
	id := r.PathValue("id")
	art, ok := s.Artifacts.Get(sid, id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", art.ContentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", art.Filename))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(art.Data)
}

// ChatID keeps the browser tabs of one user apart. It is no secret: the session decides who owns a chat.
type chatRequest struct {
	Message string `json:"message"`
	ChatID  string `json:"chat_id"`
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	sid := s.ensureSessionID(w, r)
	var req chatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxChatBody)).Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "the message is too long; upload data as a file")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	prompt := strings.TrimSpace(req.Message)
	if prompt == "" {
		writeError(w, http.StatusBadRequest, "message is required")
		return
	}

	if len(req.ChatID) > maxChatID {
		writeError(w, http.StatusBadRequest, "chat_id is too long")
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	send := func(ev agent.TurnEvent) {
		raw, err := json.Marshal(ev)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		flusher.Flush()
	}

	if s.Runtime == nil {
		msg := "LLM provider is not configured yet. Set GOOGLE_API_KEY (Gemini AI Studio), GOOGLE_GENAI_USE_VERTEXAI=true + GOOGLE_CLOUD_PROJECT (Vertex AI), OPENAI_API_KEY (FINOPS_PROVIDER=openai), or ANTHROPIC_API_KEY (FINOPS_PROVIDER=anthropic), then restart."
		if s.InitErr != "" {
			msg = fmt.Sprintf("LLM initialization error: %s\n\n%s", s.InitErr, msg)
		}
		send(agent.TurnEvent{Type: "error", Error: msg})
		return
	}

	user := caller(r)
	if user != "" {
		log.Printf("chat turn by %q", user)
	}
	err := s.Runtime.RunTurn(r.Context(), sid, cmp.Or(req.ChatID, "default"), prompt, func(ev agent.TurnEvent) {
		if ev.Type != "error" {
			send(ev)
		}
	})
	if err != nil {
		send(agent.TurnEvent{Type: "error", Error: errorText(err, user != "")})
	}
}

// errorText hides the details of a model error from remote users: they can name projects and endpoints.
func errorText(err error, remote bool) string {
	if !remote || errors.Is(err, agent.ErrChatBusy) {
		return err.Error()
	}
	log.Printf("chat turn failed: %v", err)
	return "The model did not finish the answer. Try again in a minute; the server log has the details."
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
