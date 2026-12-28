package mobius

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"log/slog"
	"net/http"
)

// OnlineLister returns the list of currently online users. It is implemented by
// RedisPresenceTracker; when nil, the APIServer falls back to the in-memory ClientMgr.
type OnlineLister interface {
	Online(ctx context.Context) ([]OnlineUser, error)
}

type logResponseWriter struct {
	http.ResponseWriter
	statusCode int
	buf        bytes.Buffer
}

func NewLogResponseWriter(w http.ResponseWriter) *logResponseWriter {
	return &logResponseWriter{w, http.StatusOK, bytes.Buffer{}}
}

func (lrw *logResponseWriter) WriteHeader(code int) {
	lrw.statusCode = code
	lrw.ResponseWriter.WriteHeader(code)
}

func (lrw *logResponseWriter) Write(b []byte) (int, error) {
	lrw.buf.Write(b)
	return lrw.ResponseWriter.Write(b)
}

// APIServer provides REST API endpoints for managing a Hotline server.
// It supports user management, banning operations, and server administration.
type APIServer struct {
	hlServer *Server
	online   OnlineLister
	logger   *slog.Logger
	mux      *http.ServeMux
	apiKey   string
}

func (srv *APIServer) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if srv.apiKey != "" && r.Header.Get("X-API-Key") != srv.apiKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (srv *APIServer) logMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lrw := NewLogResponseWriter(w)
		next.ServeHTTP(lrw, r)
		srv.logger.Info("req", "method", r.Method, "url", r.URL.Path, "remote_addr", r.RemoteAddr, "response_code", lrw.statusCode)
	})
}

// NewAPIServer creates a new APIServer instance with the specified configuration.
// It sets up all API routes and middleware.
func NewAPIServer(hlServer *Server, online OnlineLister, reloadFunc func() ReloadResults, logger *slog.Logger, apiKey string) *APIServer {
	srv := APIServer{
		hlServer: hlServer,
		online:   online,
		logger:   logger,
		mux:      http.NewServeMux(),
		apiKey:   apiKey,
	}

	srv.mux.Handle("/api/v1/online", srv.logMiddleware(srv.authMiddleware(http.HandlerFunc(srv.OnlineHandler))))
	srv.mux.Handle("/api/v1/ban", srv.logMiddleware(srv.authMiddleware(http.HandlerFunc(srv.BanHandler))))
	srv.mux.Handle("/api/v1/unban", srv.logMiddleware(srv.authMiddleware(http.HandlerFunc(srv.UnbanHandler))))
	srv.mux.Handle("/api/v1/banned/ips", srv.logMiddleware(srv.authMiddleware(http.HandlerFunc(srv.ListBannedIPsHandler))))
	srv.mux.Handle("/api/v1/banned/usernames", srv.logMiddleware(srv.authMiddleware(http.HandlerFunc(srv.ListBannedUsernamesHandler))))
	srv.mux.Handle("/api/v1/banned/nicknames", srv.logMiddleware(srv.authMiddleware(http.HandlerFunc(srv.ListBannedNicknamesHandler))))
	srv.mux.Handle("/api/v1/reload", srv.logMiddleware(srv.authMiddleware(http.HandlerFunc(srv.ReloadHandler(reloadFunc)))))
	srv.mux.Handle("/api/v1/shutdown", srv.logMiddleware(srv.authMiddleware(http.HandlerFunc(srv.ShutdownHandler))))
	srv.mux.Handle("/api/v1/stats", srv.logMiddleware(srv.authMiddleware(http.HandlerFunc(srv.RenderStats))))

	return &srv
}

// OnlineHandler returns a list of currently online users with their login, nickname, and IP address.
// GET /api/v1/online
func (srv *APIServer) OnlineHandler(w http.ResponseWriter, r *http.Request) {
	var users []map[string]string

	if srv.online != nil {
		online, err := srv.online.Online(r.Context())
		if err == nil {
			for _, u := range online {
				users = append(users, map[string]string{
					"login":    u.Login,
					"nickname": u.Nickname,
					"ip":       u.IP,
				})
			}
		}
	} else {
		for _, c := range srv.hlServer.ClientMgr.List() {
			users = append(users, map[string]string{
				"login":    c.GetAccount().Login,
				"nickname": string(c.GetUserName()),
				"ip":       c.RemoteAddr,
			})
		}
	}

	_ = json.NewEncoder(w).Encode(users)
}

// BanRequest represents a ban/unban request payload.
// At least one field (Username, Nickname, or IP) must be provided.
type BanRequest struct {
	Username string `json:"username,omitempty"`
	Nickname string `json:"nickname,omitempty"`
	IP       string `json:"ip,omitempty"`
}

// BanHandler bans a user by username, nickname, or IP address.
// The user will be disconnected if currently online and added to the ban list.
// POST /api/v1/ban
func (srv *APIServer) BanHandler(w http.ResponseWriter, r *http.Request) {
	var req BanRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}

	if req.Username == "" && req.Nickname == "" && req.IP == "" {
		http.Error(w, "username, nickname, or ip required", http.StatusBadRequest)
		return
	}

	if req.Username != "" {
		req.Username = srv.hlServer.storedLogin(req.Username)
		if err := srv.hlServer.BanList.BanUsername(req.Username); err != nil {
			http.Error(w, "failed to ban username", http.StatusInternalServerError)
			return
		}
	}
	if req.Nickname != "" {
		if err := srv.hlServer.BanList.BanNickname(req.Nickname); err != nil {
			http.Error(w, "failed to ban nickname", http.StatusInternalServerError)
			return
		}
	}
	if req.IP != "" {
		if err := srv.hlServer.BanList.Add(req.IP, nil); err != nil {
			http.Error(w, "failed to ban IP", http.StatusInternalServerError)
			return
		}
	}

	// Disconnect user if online
	for _, c := range srv.hlServer.ClientMgr.List() {
		if (req.Username != "" && c.GetAccount().Login == req.Username) ||
			(req.Nickname != "" && string(c.GetUserName()) == req.Nickname) ||
			(req.IP != "" && c.IP() == req.IP) {
			c.Disconnect()
		}
	}

	_, _ = w.Write([]byte(`{"msg":"banned"}`))
}

// UnbanHandler removes a ban for a user by username, nickname, or IP address.
// POST /api/v1/unban
func (srv *APIServer) UnbanHandler(w http.ResponseWriter, r *http.Request) {
	var req BanRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}

	if req.Username == "" && req.Nickname == "" && req.IP == "" {
		http.Error(w, "username, nickname, or ip required", http.StatusBadRequest)
		return
	}

	if req.Username != "" {
		// Also remove a legacy ban saved under the supplied spelling.
		login := srv.hlServer.storedLogin(req.Username)
		if err := srv.hlServer.BanList.UnbanUsername(req.Username); err != nil {
			http.Error(w, "failed to unban username", http.StatusInternalServerError)
			return
		}
		if login != req.Username && srv.hlServer.BanList.UnbanUsername(login) != nil {
			http.Error(w, "failed to unban username", http.StatusInternalServerError)
			return
		}
	}
	if req.Nickname != "" {
		if err := srv.hlServer.BanList.UnbanNickname(req.Nickname); err != nil {
			http.Error(w, "failed to unban nickname", http.StatusInternalServerError)
			return
		}
	}
	if req.IP != "" {
		if err := srv.hlServer.BanList.UnbanIP(req.IP); err != nil {
			http.Error(w, "failed to unban IP", http.StatusInternalServerError)
			return
		}
	}

	_, _ = w.Write([]byte(`{"msg":"unbanned"}`))
}

// ListBannedIPsHandler returns a list of all banned IP addresses.
// GET /api/v1/banned/ips
func (srv *APIServer) ListBannedIPsHandler(w http.ResponseWriter, r *http.Request) {
	ips, err := srv.hlServer.BanList.ListBannedIPs()
	if err != nil {
		http.Error(w, "failed to fetch banned IPs", http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(ips)
}

// ListBannedUsernamesHandler returns a list of all banned usernames.
// GET /api/v1/banned/usernames
func (srv *APIServer) ListBannedUsernamesHandler(w http.ResponseWriter, r *http.Request) {
	users, err := srv.hlServer.BanList.ListBannedUsernames()
	if err != nil {
		http.Error(w, "failed to fetch banned usernames", http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(users)
}

// ListBannedNicknamesHandler returns a list of all banned nicknames.
// GET /api/v1/banned/nicknames
func (srv *APIServer) ListBannedNicknamesHandler(w http.ResponseWriter, r *http.Request) {
	nicks, err := srv.hlServer.BanList.ListBannedNicknames()
	if err != nil {
		http.Error(w, "failed to fetch banned nicknames", http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(nicks)
}

// ShutdownHandler gracefully shuts down the server with a custom message.
// The message is sent to all connected clients before shutdown.
// POST /api/v1/shutdown
func (srv *APIServer) ShutdownHandler(w http.ResponseWriter, r *http.Request) {
	msg, err := io.ReadAll(r.Body)
	if err != nil || len(msg) == 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	go srv.hlServer.Shutdown(msg)

	_, _ = io.WriteString(w, `{ "msg": "server shutting down" }`)
}

// ReloadResults omits components that are not configured. Error details belong
// in the server log, never in an API response that could disclose file contents.
type ReloadResults map[string]bool

type ReloadResponse struct {
	Message    string        `json:"msg"`
	OK         bool          `json:"ok"`
	Components ReloadResults `json:"components"`
}

// ReloadHandler keeps the existing HTTP 200 for completed reload attempts.
func (srv *APIServer) ReloadHandler(reloadFunc func() ReloadResults) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		result := ReloadResponse{Message: "config reloaded", OK: true, Components: reloadFunc()}
		for _, ok := range result.Components {
			if !ok {
				result.OK = false
				result.Message = "reload incomplete"
				break
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	}
}

// RenderStats returns current server statistics and metrics in JSON format.
// GET /api/v1/stats
func (srv *APIServer) RenderStats(w http.ResponseWriter, _ *http.Request) {
	u, err := json.Marshal(srv.hlServer.CurrentStats())
	if err != nil {
		http.Error(w, "failed to marshal stats", http.StatusInternalServerError)
		return
	}

	_, _ = w.Write(u)
}

// Serve starts the API server on the specified port.
// This is a blocking call that will run until the server is shut down.
func (srv *APIServer) Serve(port string) {
	err := http.ListenAndServe(port, srv.mux)
	if err != nil {
		log.Fatal(err)
	}
}
