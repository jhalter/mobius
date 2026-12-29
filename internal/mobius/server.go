package mobius

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jhalter/hotline"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/time/rate"
)

type contextKey string

var contextKeyReq = contextKey("req")

type requestCtx struct {
	remoteAddr string
	connection *connectionLog
}

type Server struct {
	NetInterface string
	Port         int

	rateLimiters   map[string]*rateLimiterEntry
	rateLimitersMu sync.Mutex

	handlers map[hotline.TranType]HandlerFunc

	Config         Config                 // immutable startup settings
	live           atomic.Pointer[Config] // read via liveConfig
	trackerChanged chan struct{}
	Logger         *slog.Logger

	TrackerPassID uint32

	Stats Counter

	searchSlots chan struct{}
	filenames   *filenameIndex
	FS          FileStore // Storage backend to use for File storage

	// accountFileRootResolver maps per-account file-library roots into the namespace expected by
	// FS. It is immutable after server construction.
	accountFileRootResolver func(string) string

	Agreement io.ReadSeeker

	banner       BannerImage // data and type change together on reload, guarded by bannerMu
	bannerMu     sync.RWMutex
	bannerSource *bannerSource
	bannerPool   []BannerImage // immutable image snapshots; also guarded by bannerMu

	FileTransferMgr FileTransferMgr
	// Downloads enforces MaxDownloads and MaxDownloadsPerClient. NewServer creates it; when it is
	// nil, as in test-constructed Servers, downloads are not limited.
	Downloads       *DownloadQueue
	ChatMgr         ChatManager
	ClientMgr       ClientManager
	AccountManager  AccountManager
	ThreadedNewsMgr ThreadedNewsMgr
	BanList         BanMgr

	// uploads keeps a file from being changed or moved while it is still arriving.
	uploads activeUploads

	MessageBoard MessageBoard

	// Presence optionally records user session lifecycle events for an external online-user
	// list. When nil, online presence is derived from ClientMgr.
	Presence PresenceTracker

	// TrackerRegistrar sends registrations to trackers. Tests replace it to see what is sent.
	TrackerRegistrar TrackerRegistrar

	TextDecoder *encoding.Decoder
	TextEncoder *encoding.Encoder

	TLSConfig *tls.Config
	TLSPort   int

	// connRateLimit and connRateBurst bound how frequently a single IP may connect. They default to
	// the production values (perIPRateLimit, perIPRateBurst) and are overridable via WithConnectionRateLimit,
	// which tests set to rate.Inf to avoid the 2s-per-connection throttle.
	connRateLimit rate.Limit
	connRateBurst int

	// loginTimeout and transferHeaderTimeout bound how long a connection may stay open before it
	// identifies itself. Zero selects the defaults; tests shorten them.
	loginTimeout          time.Duration
	transferHeaderTimeout time.Duration

	messageBoardCut sync.Once // logs once that the message board is sent cut short
	agreementCut    sync.Once // logs once that the agreement is sent cut short

	shutdownInit sync.Once     // lazily creates shutdownCh so Shutdown works on test-constructed Servers
	shutdownOnce sync.Once     // guards close(shutdownCh)
	shutdownCh   chan struct{} // closed by Shutdown to stop ListenAndServe

	// activeConns tracks every accepted connection (sessions and file transfers) so shutdown can
	// force-close them, which unblocks their read loops.  connWG counts the goroutines serving
	// them (including the client writer goroutines) so ListenAndServe can wait for all of them to
	// finish before returning.  activeConns is lazily initialized under activeConnsMu so
	// test-constructed Servers keep working.
	activeConns   map[io.Closer]struct{}
	activeConnsMu sync.Mutex
	connsClosed   bool // set once shutdown force-closes connections; later conns are closed on arrival
	connWG        sync.WaitGroup

	// ipSessions counts open connections by remote address, for MaxConnectionsPerIP. It is
	// lazily initialized under ipSessionsMu so test-constructed Servers keep working.
	ipSessions   map[netip.Addr]int
	ipSessionsMu sync.Mutex
}

// sessionAddr returns the address a connection counts against for MaxConnectionsPerIP. IPv4
// addresses seen through an IPv6 socket count as plain IPv4.
func sessionAddr(remoteAddr string) (netip.Addr, bool) {
	ap, err := netip.ParseAddrPort(remoteAddr)
	if err != nil {
		return netip.Addr{}, false
	}
	return ap.Addr().Unmap().WithZone(""), true
}

// acquireIPSession counts a new connection from addr and reports whether it is within
// MaxConnectionsPerIP. Checking and counting together means simultaneous connections cannot both
// slip under the limit. A connection that is let in must call releaseIPSession when it ends.
func (s *Server) acquireIPSession(addr netip.Addr) bool {
	s.ipSessionsMu.Lock()
	defer s.ipSessionsMu.Unlock()

	if limit := s.liveConfig().MaxConnectionsPerIP; limit > 0 && s.ipSessions[addr] >= limit {
		return false
	}
	if s.ipSessions == nil {
		s.ipSessions = make(map[netip.Addr]int)
	}
	s.ipSessions[addr]++
	return true
}

func (s *Server) releaseIPSession(addr netip.Addr) {
	s.ipSessionsMu.Lock()
	defer s.ipSessionsMu.Unlock()

	if s.ipSessions[addr] <= 1 {
		delete(s.ipSessions, addr)
		return
	}
	s.ipSessions[addr]--
}

func (s *Server) initShutdownCh() {
	s.shutdownInit.Do(func() { s.shutdownCh = make(chan struct{}) })
}

// trackConn registers an accepted connection for forced close on shutdown.  It reports whether
// the connection was registered: once shutdown has begun the connection is closed instead, and
// the caller must not serve it.
func (s *Server) trackConn(conn io.Closer) bool {
	s.activeConnsMu.Lock()
	defer s.activeConnsMu.Unlock()

	if s.connsClosed {
		_ = conn.Close()
		return false
	}
	if s.activeConns == nil {
		s.activeConns = make(map[io.Closer]struct{})
	}
	s.activeConns[conn] = struct{}{}
	return true
}

func (s *Server) untrackConn(conn io.Closer) {
	s.activeConnsMu.Lock()
	defer s.activeConnsMu.Unlock()

	delete(s.activeConns, conn)
}

// closeActiveConns force-closes all tracked connections, unblocking the read loops of the
// goroutines serving them.  Connections accepted after this are closed on arrival by trackConn.
func (s *Server) closeActiveConns() {
	s.activeConnsMu.Lock()
	defer s.activeConnsMu.Unlock()

	s.connsClosed = true
	for conn := range s.activeConns {
		_ = conn.Close()
	}
}

// Banner returns the server banner image.  Callers must not modify the returned slice.
func (s *Server) Banner() []byte {
	s.bannerMu.RLock()
	defer s.bannerMu.RUnlock()

	return s.banner.Data
}

// SetBanner replaces the server banner image.
func (s *Server) SetBanner(banner []byte) {
	s.setBannerImage(BannerImage{Data: banner, TypeCode: hotline.FileTypeFromFilename(s.Config.BannerFile).TypeCode})
}

// setBannerImage replaces the single-file banner, whose type may differ from
// the configured filename when serving the embedded default.
func (s *Server) setBannerImage(banner BannerImage) {
	s.bannerMu.Lock()
	defer s.bannerMu.Unlock()

	s.banner = banner
}

type Option = func(s *Server)

func WithConfig(config Config) func(s *Server) {
	return func(s *Server) {
		s.Config = config
	}
}

func WithLogger(logger *slog.Logger) func(s *Server) {
	return func(s *Server) {
		s.Logger = logger
	}
}

// WithPort optionally overrides the default TCP port.
func WithPort(port int) func(s *Server) {
	return func(s *Server) {
		s.Port = port
	}
}

// WithInterface optionally sets a specific interface to listen on.
func WithInterface(netInterface string) func(s *Server) {
	return func(s *Server) {
		s.NetInterface = netInterface
	}
}

// WithTrackerRegistrar optionally sets a custom tracker registrar (useful for testing).
func WithTrackerRegistrar(registrar TrackerRegistrar) func(s *Server) {
	return func(s *Server) {
		s.TrackerRegistrar = registrar
	}
}

// WithPresenceTracker optionally sets a PresenceTracker to record user session lifecycle events.
func WithPresenceTracker(p PresenceTracker) func(s *Server) {
	return func(s *Server) {
		s.Presence = p
	}
}

// WithFileStore sets the storage backend for the file library. Defaults to OSFileStore.
func WithFileStore(fs FileStore) func(s *Server) {
	return func(s *Server) {
		s.FS = fs
	}
}

// WithAccountFileRootResolver sets how per-account FileRoot values are mapped into the selected
// file store's namespace. By default values are used verbatim.
func WithAccountFileRootResolver(resolve func(string) string) func(s *Server) {
	return func(s *Server) {
		s.accountFileRootResolver = resolve
	}
}

func (s *Server) resolveAccountFileRoot(fileRoot string) string {
	if s.accountFileRootResolver == nil {
		return fileRoot
	}

	return s.accountFileRootResolver(fileRoot)
}

// WithTLS optionally enables TLS support on the specified port.
func WithTLS(tlsConfig *tls.Config, port int) func(s *Server) {
	return func(s *Server) {
		s.TLSConfig = tlsConfig
		s.TLSPort = port
	}
}

// WithConnectionRateLimit overrides the per-IP connection rate limit. limit is the sustained rate
// (connections per second) and burst the bucket size. Pass rate.Inf to disable throttling, e.g. in
// tests that open several connections in quick succession.
func WithConnectionRateLimit(limit rate.Limit, burst int) func(s *Server) {
	return func(s *Server) {
		s.connRateLimit = limit
		s.connRateBurst = burst
	}
}

type ServerConfig struct {
}

func NewServer(options ...Option) (*Server, error) {
	server := Server{
		searchSlots:      make(chan struct{}, 4),
		handlers:         make(map[hotline.TranType]HandlerFunc),
		rateLimiters:     make(map[string]*rateLimiterEntry),
		FS:               NewOSFileStore(),
		ChatMgr:          NewMemChatManager(),
		ClientMgr:        NewMemClientMgr(),
		FileTransferMgr:  NewMemFileTransferMgr(),
		Stats:            NewStats(),
		TrackerRegistrar: udpTrackerRegistrar{},
		trackerChanged:   make(chan struct{}, 1),
		connRateLimit:    perIPRateLimit,
		connRateBurst:    perIPRateBurst,
	}

	for _, opt := range options {
		opt(&server)
	}

	if store, ok := server.FS.(rootedStore); ok {
		store.AllowRoot(server.Config.FileRoot)
	}

	server.Downloads = NewDownloadQueue(server.Config.MaxDownloads, server.Config.MaxDownloadsPerClient, server.Stats)

	// Initialize text encoding based on config.
	switch server.Config.Encoding {
	case "utf8":
		server.TextDecoder = encoding.Nop.NewDecoder()
		server.TextEncoder = encoding.Nop.NewEncoder()
	default:
		server.TextDecoder = charmap.Macintosh.NewDecoder()
		server.TextEncoder = charmap.Macintosh.NewEncoder()
	}

	if store, ok := server.FS.(indexStore); ok && server.Config.EnableFileSearch {
		server.Config.searchFilter = newSearchFilter(server.Config.IgnoreFiles)
		server.filenames = &filenameIndex{
			server: &server, store: store, ctx: context.Background(),
			roots: make(map[string]*indexBuild),
		}
		store.enableIndex(server.filenames)
	}

	// generate a new random passID for tracker registration
	var passID [4]byte
	if _, err := rand.Read(passID[:]); err != nil {
		return nil, err
	}
	server.TrackerPassID = binary.BigEndian.Uint32(passID[:])

	return &server, nil
}

// downloadQueue returns the server's download queue, or nil when downloads are not limited.
func (s *Server) downloadQueue() *DownloadQueue {
	if s == nil {
		return nil
	}
	return s.Downloads
}

func (s *Server) CurrentStats() StatValues {
	return s.Stats.Values()
}

// ListenAndServe starts the Hotline and file transfer listeners and blocks until the context is
// canceled, Shutdown is called, or a serve loop fails.  Canceling the context closes all
// listeners, which unblocks their accept loops.  Accepted connections are then force-closed and
// ListenAndServe waits for every session and file transfer goroutine to finish before returning.
func (s *Server) ListenAndServe(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Cancel the context when Shutdown is called.
	s.initShutdownCh()
	go func() {
		select {
		case <-s.shutdownCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	if s.filenames != nil {
		s.filenames.start(ctx)
	}
	go s.registerWithTrackers(ctx)
	go s.keepaliveHandler(ctx)

	errCh := make(chan error, 4)

	listen := func(port int, serve func(context.Context, net.Listener) error) error {
		ln, err := net.Listen("tcp", fmt.Sprintf("%s:%v", s.NetInterface, port))
		if err != nil {
			return err
		}

		// Close the listener when the context is canceled to unblock Accept.
		go func() {
			<-ctx.Done()
			_ = ln.Close()
		}()

		go func() { errCh <- serve(ctx, ln) }()

		return nil
	}

	if err := listen(s.Port, s.Serve); err != nil {
		return err
	}
	if err := listen(s.Port+1, s.ServeFileTransfers); err != nil {
		return err
	}

	if s.TLSConfig != nil {
		if err := listen(s.TLSPort, s.ServeWithTLS); err != nil {
			return err
		}
		if err := listen(s.TLSPort+1, s.ServeFileTransfersWithTLS); err != nil {
			return err
		}
	}

	// Block until the first serve loop returns, then cancel to close the remaining listeners and
	// stop their serve loops.
	err := <-errCh
	if ctx.Err() != nil {
		s.Logger.Info("Server shutting down")
	}
	cancel()

	// Force-close accepted connections to unblock their read loops, then wait for every session,
	// file transfer, and client writer goroutine to finish before returning.
	s.closeActiveConns()
	s.connWG.Wait()

	return err
}

func (s *Server) ServeFileTransfers(ctx context.Context, ln net.Listener) error {
	var delay time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, net.ErrClosed) {
				return err
			}

			s.Logger.Error("Error accepting file transfer connection", "err", err)
			if !waitAfterAcceptError(ctx, &delay) {
				return ctx.Err()
			}
			continue
		}
		delay = 0

		s.connWG.Add(1)
		go func() {
			defer s.connWG.Done()

			if !s.trackConn(conn) {
				return
			}
			defer s.untrackConn(conn)
			defer func() { _ = conn.Close() }()

			err := s.handleFileTransfer(
				context.WithValue(ctx, contextKeyReq, requestCtx{remoteAddr: conn.RemoteAddr().String()}),
				conn,
			)

			if err != nil {
				level := slog.LevelError
				// Until a request matches a pending transfer, malformed traffic and
				// TLS failures are usually probes, not failed uploads or downloads.
				if errors.Is(err, errFileTransferRequest) || errors.Is(err, errFileTransferReference) {
					level = slog.LevelDebug
				}
				if errors.Is(err, ErrTransferCancelled) {
					s.Logger.Info("Download cancelled by client", "remote_addr", conn.RemoteAddr().String())
					return
				}
				if errors.Is(err, ErrTransferSessionEnded) {
					s.Logger.Info("Transfer ended with its session", "remote_addr", conn.RemoteAddr().String())
					return
				}
				s.Logger.Log(ctx, level, "file transfer error",
					"remote_addr", conn.RemoteAddr().String(),
					"local_addr", conn.LocalAddr().String(), "err", err)
			}
		}()
	}
}

func (s *Server) ServeWithTLS(ctx context.Context, ln net.Listener) error {
	return s.Serve(ctx, tls.NewListener(ln, s.TLSConfig))
}

func (s *Server) ServeFileTransfersWithTLS(ctx context.Context, ln net.Listener) error {
	return s.ServeFileTransfers(ctx, tls.NewListener(ln, s.TLSConfig))
}

// Send routes t to the send queue of the client identified by t.ClientID.  Transactions for
// clients that are no longer connected are dropped.
func (s *Server) Send(t Transaction) {
	if c := s.ClientMgr.Get(t.ClientID); c != nil {
		if t.last {
			c.hangUpAfter(t)
			return
		}
		c.Send(t)
	}
}

// perIPRateLimit and perIPRateBurst control how often an IP address can connect before being
// throttled: 10 connections at once, and one more every 3 seconds. The original servers allow 10
// connections in 30 seconds, which lets several people behind one router, or a client that
// reconnects at once, in.
const (
	perIPRateLimit = rate.Limit(1.0 / 3)
	perIPRateBurst = 10
)

// rateLimiterTTL is how long the rate limiter for an idle IP address is retained before eviction.
const rateLimiterTTL = 7 * 24 * time.Hour

type rateLimiterEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// sweepRateLimiters evicts rate limiters for IP addresses that have not connected recently, so
// the rate limiter map does not grow unbounded over the lifetime of the server.
func (s *Server) sweepRateLimiters() {
	cutoff := time.Now().Add(-rateLimiterTTL)

	s.rateLimitersMu.Lock()
	defer s.rateLimitersMu.Unlock()

	for ip, entry := range s.rateLimiters {
		if entry.lastSeen.Before(cutoff) {
			delete(s.rateLimiters, ip)
		}
	}
}

func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	var delay time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			// Context cancellation closes the listener, unblocking Accept.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, net.ErrClosed) {
				return err
			}

			s.Logger.Error("Error accepting connection", "err", err)
			if !waitAfterAcceptError(ctx, &delay) {
				return ctx.Err()
			}
			continue
		}
		delay = 0

		s.connWG.Add(1)
		go func() {
			defer s.connWG.Done()

			if !s.trackConn(conn) {
				return
			}
			defer s.untrackConn(conn)

			ipAddr, _, _ := net.SplitHostPort(conn.RemoteAddr().String())

			log := newConnectionLog(s.Logger, conn.RemoteAddr().String())
			var serveErr error
			defer func() { log.closed(ctx, serveErr) }()
			connCtx := context.WithValue(ctx, contextKeyReq, requestCtx{
				remoteAddr: conn.RemoteAddr().String(),
				connection: log,
			})

			log.logger.Info("Connection established")
			defer func() { _ = conn.Close() }()

			// Check if we have an existing rate limit for the IP and create one if we do not.
			s.rateLimitersMu.Lock()
			entry, ok := s.rateLimiters[ipAddr]
			if !ok {
				entry = &rateLimiterEntry{limiter: rate.NewLimiter(s.connRateLimit, s.connRateBurst)}
				s.rateLimiters[ipAddr] = entry
			}
			entry.lastSeen = time.Now()
			rl := entry.limiter
			s.rateLimitersMu.Unlock()

			// Check if the rate limit is exceeded and close the connection if so.
			if !rl.Allow() {
				log.reason = "rate_limited"
				_ = conn.Close()
				return
			}

			serveErr = s.handleNewConnection(connCtx, conn, conn.RemoteAddr().String())
		}()
	}
}

const (
	minAcceptBackoff = 5 * time.Millisecond
	maxAcceptBackoff = time.Second
)

// waitAfterAcceptError pauses before the next Accept so that a persistent failure, such as
// running out of file descriptors, neither spins nor stops the server: new connections are
// refused until it clears. delay doubles from minAcceptBackoff up to maxAcceptBackoff; callers
// reset it to zero after a successful Accept. It returns false if ctx ends while waiting.
func waitAfterAcceptError(ctx context.Context, delay *time.Duration) bool {
	if *delay == 0 {
		*delay = minAcceptBackoff
	} else {
		*delay = min(*delay*2, maxAcceptBackoff)
	}

	timer := time.NewTimer(*delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

const (
	// defaultLoginTimeout bounds the handshake and login transaction on the session port. Logged
	// in sessions have no read timeout: older clients send no keepalives while idle.
	defaultLoginTimeout = 30 * time.Second

	// defaultTransferHeaderTimeout bounds the wait for the 16-byte header on the file transfer
	// port. Clients send it immediately after connecting.
	defaultTransferHeaderTimeout = 10 * time.Second
)

// readDeadliner is implemented by net.Conn and tls.Conn. Connections without it, such as the
// in-memory connections used by tests, are not timed.
type readDeadliner interface {
	SetReadDeadline(time.Time) error
}

// setReadTimeout sets a read deadline d from now on conn, or clears it when d is zero.
func setReadTimeout(conn any, d time.Duration) {
	c, ok := conn.(readDeadliner)
	if !ok {
		return
	}
	var deadline time.Time
	if d > 0 {
		deadline = time.Now().Add(d)
	}
	_ = c.SetReadDeadline(deadline)
}

const (
	// transferIdleTimeout is how long a transfer waits to hear from a client that has nothing
	// left to receive.
	transferIdleTimeout = time.Minute

	// slowestTransferRate is the rate, in bytes per second, at which a client is taken to receive
	// what it was sent, at the least: that of a 9600 baud modem.
	slowestTransferRate = 1 << 10

	// maxTransferReceiveWait bounds the time a client is given to receive what it was sent. The
	// system's buffers hold a few megabytes at most, whatever the size of the file.
	maxTransferReceiveWait = time.Hour
)

// idleReadWriter bounds each wait for the client without limiting the total transfer time.
// A stalled upload would otherwise hold its destination for as long as its connection stays
// open.
//
// A wait that follows something sent allows for it. A write returns once the system has taken
// the data, which may be long before the client has it all: in a folder download a slow client
// is still receiving a file when the server begins to wait for what it wants next. The wait
// therefore grows with what was sent since the client was last heard from.
type idleReadWriter struct {
	io.ReadWriter
	unanswered atomic.Int64 // bytes written since the last read that returned any
}

func newIdleReadWriter(rw io.ReadWriter) *idleReadWriter {
	return &idleReadWriter{ReadWriter: rw}
}

func (rw *idleReadWriter) Read(p []byte) (int, error) {
	receive := min(rw.unanswered.Load()/slowestTransferRate, int64(maxTransferReceiveWait/time.Second))
	setReadTimeout(rw.ReadWriter, transferIdleTimeout+time.Duration(receive)*time.Second)
	n, err := rw.ReadWriter.Read(p)
	if n > 0 {
		rw.unanswered.Store(0)
	}
	return n, err
}

func (rw *idleReadWriter) Write(p []byte) (int, error) {
	n, err := rw.ReadWriter.Write(p)
	rw.unanswered.Add(int64(n))
	return n, err
}

func (s *Server) loginTimeoutOrDefault() time.Duration {
	if s.loginTimeout > 0 {
		return s.loginTimeout
	}
	return defaultLoginTimeout
}

func (s *Server) transferHeaderTimeoutOrDefault() time.Duration {
	if s.transferHeaderTimeout > 0 {
		return s.transferHeaderTimeout
	}
	return defaultTransferHeaderTimeout
}

// time in seconds between tracker re-registration
const trackerUpdateFrequency = 300

// parseTrackerPassword extracts the password from a tracker address in format "host:port:password"
// Returns empty string if no password is present or if the format is invalid
// For addresses with more than 3 parts (like passwords containing colons), everything after the second colon is treated as the password
func parseTrackerPassword(trackerAddr string) string {
	splitAddr := strings.Split(trackerAddr, ":")
	if len(splitAddr) >= 3 {
		// Join everything from the third part onwards (index 2+) to handle passwords with colons
		return strings.Join(splitAddr[2:], ":")
	}
	return ""
}

// trackerDialAddr returns the host and port of a configured tracker, without any password.
func trackerDialAddr(trackerAddr string) string {
	if password := parseTrackerPassword(trackerAddr); password != "" {
		return strings.TrimSuffix(trackerAddr, ":"+password)
	}
	return trackerAddr
}

// TrackerRegistrar sends a registration to a configured tracker: a host and port, optionally
// followed by ":" and the tracker's password.
type TrackerRegistrar interface {
	Register(tracker string, registration *hotline.TrackerRegistration) error
}

// udpTrackerRegistrar is the TrackerRegistrar a server uses unless told otherwise: it sends each
// registration to the tracker as a UDP datagram.
type udpTrackerRegistrar struct{}

func (udpTrackerRegistrar) Register(tracker string, registration *hotline.TrackerRegistration) error {
	return hotline.RegisterWithTracker(context.Background(), trackerDialAddr(tracker), *registration)
}

// redactTrackerAddr returns trackerAddr with any password replaced, for logging.
func redactTrackerAddr(trackerAddr string) string {
	if password := parseTrackerPassword(trackerAddr); password != "" {
		return strings.TrimSuffix(trackerAddr, ":"+password) + ":<redacted>"
	}
	return trackerAddr
}

// redactTrackerErr returns err's message without the tracker's password, which dial errors
// can include as part of the address.
func redactTrackerErr(trackerAddr string, err error) string {
	msg := err.Error()
	if password := parseTrackerPassword(trackerAddr); password != "" {
		msg = strings.ReplaceAll(msg, password, "<redacted>")
	}
	return msg
}

// registerWithAllTrackers performs tracker registration for all configured trackers
func (s *Server) registerWithAllTrackers() {
	cfg := s.liveConfig()
	if !cfg.EnableTrackerRegistration {
		return
	}

	for _, t := range cfg.Trackers {
		tr := &hotline.TrackerRegistration{
			UserCount:   uint16(min(len(s.listedClients()), math.MaxUint16)),
			PassID:      s.TrackerPassID,
			Name:        cfg.Name,
			Description: cfg.Description,
			Port:        uint16(s.Port),
			TLSPort:     uint16(s.TLSPort),
		}

		tr.Password = parseTrackerPassword(t)

		if err := s.TrackerRegistrar.Register(t, tr); err != nil {
			s.Logger.Error("Unable to register with tracker", "tracker", redactTrackerAddr(t), "err", redactTrackerErr(t, err))
		}
	}
}

// registerWithTrackers runs every trackerUpdateFrequency seconds to update the server's tracker entry on all configured
// trackers.
func (s *Server) registerWithTrackers(ctx context.Context) {
	cfg := s.liveConfig()
	if cfg.EnableTrackerRegistration {
		trackers := make([]string, len(cfg.Trackers))
		for i, t := range cfg.Trackers {
			trackers[i] = redactTrackerAddr(t)
		}
		s.Logger.Info("Tracker registration enabled", "trackers", trackers)
	}

	// Do the first registration immediately
	s.registerWithAllTrackers()

	ticker := time.NewTicker(trackerUpdateFrequency * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.trackerChanged:
			s.registerWithAllTrackers()
		case <-ticker.C:
			s.registerWithAllTrackers()
		}
	}
}

const (
	userIdleSeconds   = 300 // time in seconds before an inactive user is marked idle
	idleCheckInterval = 10  // time in seconds to check for idle users
)

// keepaliveHandler runs every idleCheckInterval seconds and increments a user's idle time by idleCheckInterval seconds.
// If the updated idle time exceeds userIdleSeconds and the user was not previously idle, we notify all connected clients
// that the user has gone idle.  For most clients, this turns the user grey in the user list.
// It also sweeps stale per-IP rate limiters on each tick.
func (s *Server) keepaliveHandler(ctx context.Context) {
	ticker := time.NewTicker(idleCheckInterval * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, c := range s.presentClients() {
				if c.incrementIdleTime(idleCheckInterval) {
					c.notifyAwayChange()
				}
			}

			s.sweepRateLimiters()
		}
	}
}

func (s *Server) NewClientConn(conn io.ReadWriteCloser, remoteAddr string) *ClientConn {
	clientConn := &ClientConn{
		Connection: conn,
		Server:     s,
		RemoteAddr: remoteAddr,

		ClientFileTransferMgr: NewClientFileTransferMgr(),
	}

	return clientConn
}

// refuseLogin answers a login with an error, as the original servers do: clients show the text of
// the reply, and close the connection themselves. Closing it here could keep them from reading the
// reply. Whatever else the client sends is ignored, and it has as long to hang up as it had to log
// in.
func (s *Server) refuseLogin(rwc io.ReadWriter, login *Transaction, message string) error {
	var c ClientConn
	if err := writeBinary(rwc, c.NewErrReply(login, message)[0]); err != nil {
		return err
	}
	setReadTimeout(rwc, s.loginTimeoutOrDefault())
	_, _ = io.Copy(io.Discard, io.LimitReader(rwc, maxRequestSize))
	return nil
}

// storedLogin resolves the spelling used by sessions and username bans. A ban
// may also name a login for which there is no account.
func (s *Server) storedLogin(login string) string {
	if account := s.AccountManager.Get(login); account != nil {
		return account.Login
	}
	return login
}

// handleNewConnection takes a new net.Conn and performs the initial login sequence
func (s *Server) handleNewConnection(ctx context.Context, rwc io.ReadWriteCloser, remoteAddr string) (err error) {
	req, _ := ctx.Value(contextKeyReq).(requestCtx)
	log := req.connection
	if log == nil {
		log = newConnectionLog(s.Logger, remoteAddr)
		log.logger.Info("Connection established")
		defer func() { log.closed(ctx, err) }()
	}
	defer func() {
		if r := recover(); r != nil {
			log.logger.Error("PANIC", "err", r, "trace", string(debug.Stack()))
			err = errors.New("panic handling connection")
		}
	}()

	// A connection must complete the handshake and send its login promptly. The deadline is
	// cleared once the login transaction has been read.
	setReadTimeout(rwc, s.loginTimeoutOrDefault())

	if err := hotline.AcceptHandshake(rwc); err != nil {
		return fmt.Errorf("perform handshake: %w", err)
	}
	log.handshakeOK = true
	log.stage = "login"

	// Count the connection against its address for as long as it lasts, logged in or not. One over
	// the limit is closed without a word, as in the original server.
	if addr, ok := sessionAddr(remoteAddr); ok {
		if !s.acquireIPSession(addr) {
			log.reason = "too_many_connections"
			log.logger.Debug("Disconnecting address over MaxConnectionsPerIP")
			return nil
		}
		defer s.releaseIPSession(addr)
	}

	// Create a new scanner for parsing incoming bytes into transaction tokens
	reader := &transactionReader{Reader: rwc}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 4096), maxRequestSize)
	scanner.Split(newRequestAssembler().Split)

	if !scanner.Scan() {
		if err := reader.scanError(scanner); err != nil {
			return fmt.Errorf("read login: %w: %w", errTransactionRead, err)
		}
		return nil // Peer closed after the handshake without sending a login.
	}

	setReadTimeout(rwc, 0)

	// Make a new []byte slice and copy the scanner bytes to it.  This is critical to avoid a data race as the
	// scanner re-uses the buffer for subsequent scans.
	buf := make([]byte, len(scanner.Bytes()))
	copy(buf, scanner.Bytes())

	var clientLogin Transaction
	if err := clientLogin.UnmarshalBinary(buf); err != nil {
		return fmt.Errorf("decode login: %w: %w", errInvalidTransaction, err)
	}

	// Hotline Server 1.9.1 hangs up on a connection whose first request is not a login.
	if clientLogin.IsReply || clientLogin.Type != hotline.TranLogin {
		return fmt.Errorf("expected a login request (type %d, reply %t): %w", clientLogin.Type, clientLogin.IsReply, errInvalidTransaction)
	}

	login := clientLogin.Field(hotline.FieldUserLogin).DecodeObfuscatedString()
	if login == "" {
		login = hotline.GuestAccount
	}
	login = s.storedLogin(login)
	log.login = login

	// Check if remoteAddr is present in the ban list, we do this after we have the login name
	ipAddr, _, _ := net.SplitHostPort(remoteAddr)

	if s.BanList != nil && s.BanList.IsUsernameBanned(login) {
		log.reason = "banned_username"
		_ = s.BanList.Add(ipAddr, nil)
		log.logger.Debug("Refusing banned user", "login", login)
		return s.refuseLogin(rwc, &clientLogin, ErrMsgPermanentBan)
	}

	// Check if IP is banned
	if s.BanList != nil {
		if isBanned, banUntil := s.BanList.IsBanned(ipAddr); isBanned {
			// permaban
			if banUntil == nil {
				log.reason = "banned_ip"
				log.logger.Debug("Refusing permanently banned IP")
				return s.refuseLogin(rwc, &clientLogin, ErrMsgPermanentBan)
			}
			// temporary ban
			if time.Now().Before(*banUntil) {
				log.reason = "banned_ip"
				log.logger.Debug("Refusing temporarily banned IP")
				return s.refuseLogin(rwc, &clientLogin, ErrMsgTemporaryBan)
			}
		}
	}

	c := s.NewClientConn(rwc, remoteAddr)
	c.Logger = log.logger.With("login", login)

	// Start the client's writer goroutine: the single writer to the connection, which preserves
	// transaction ordering and prevents interleaved writes.  It exits when the send queue is
	// closed by Disconnect, so it is joined by the same WaitGroup as the session goroutines.
	s.connWG.Add(1)
	go func() {
		defer s.connWG.Done()
		c.writeLoop()
	}()

	// Remove the client from the list of connected clients when they disconnect
	admitted := false
	defer func() {
		if admitted && s.Presence != nil {
			s.Presence.UserDisconnected(login, string(c.GetUserName()), ipAddr)
		}
		c.sessionEnded()
	}()

	encodedPassword := clientLogin.Field(hotline.FieldUserPassword).Data
	c.setVersion(clientLogin.Field(hotline.FieldVersion).Data)
	caps := s.negotiatedCapabilities(&clientLogin)
	c.largeFiles = caps.Has(hotline.LargeFiles)
	c.fileSearch = caps.Has(hotline.CapabilityFileSearch)

	// If authentication fails, send an error reply
	if !c.Authenticate(login, encodedPassword) {
		log.reason = "authentication_failed"
		c.Logger.Info("Authentication failed")
		return s.refuseLogin(rwc, &clientLogin, "Incorrect login.")
	}
	log.authenticated = true
	c.Logger.Info("Authentication succeeded")

	if clientLogin.Field(hotline.FieldUserIconID).Data != nil {
		c.SetIcon(clientLogin.Field(hotline.FieldUserIconID).Data)
	}

	account := c.Server.AccountManager.Get(login)
	if account == nil {
		return errors.New("authenticated account no longer exists")
	}
	c.SetAccount(account)
	login = account.Login // as the account is kept, whatever case the client wrote

	if sentName := clientLogin.Field(hotline.FieldUserName).Data; sentName != nil {
		c.askName(sentName)
		name := sentName
		if !c.Authorize(hotline.AccessAnyName) {
			name = []byte(account.Name)
		}
		// An empty name stays empty here: the client is yet to give one.
		if len(name) != 0 {
			name = nickname(name)
		}
		c.SetUserName(name)

		// Legacy clients set their nickname here instead of in TranAgreed. Check the
		// resolved name before publishing the client or sending a successful login reply.
		if c.nicknameBanned(sentName) {
			log.reason = "banned_nickname"
			if err := s.BanList.Add(ipAddr, nil); err != nil {
				c.Logger.Error("Failed to ban IP for banned nickname", "err", err)
			}
			c.Logger.Debug("Refusing banned nickname", "name", string(c.GetUserName()))
			return s.refuseLogin(rwc, &clientLogin, ErrMsgPermanentBan)
		}
	}

	c.updateAccessFlags()

	// A login with a name and an icon other than 0 is the 1.2.3 client's, which sends no 121
	// Agreed: its user is let straight in. As on the original servers, any other login leaves the
	// user out of sight until the client sends 121 Agreed.
	c.awaitingAgreement = len(c.GetUserName()) == 0 || c.GetIcon() == 0
	c.agreed = !c.awaitingAgreement

	admitted = true
	if s.Presence != nil {
		s.Presence.UserConnected(login, ipAddr)
	}

	// Publish the client to the manager only now that its session state (Account, Version,
	// UserName, Flags) is fully initialized.  Other goroutines iterate ClientMgr.List() and
	// dereference Account, so a client must never be visible before login completes.
	s.ClientMgr.Add(c)

	loginFields := []hotline.Field{
		hotline.NewField(hotline.FieldVersion, []byte{0x00, 0xbe}),
		hotline.NewField(hotline.FieldCommunityBannerID, []byte{0, 0}),
		hotline.NewField(hotline.FieldServerName, []byte(s.liveConfig().Name)),
	}
	if caps != 0 {
		loginFields = append(loginFields, caps.Field())
	}
	c.Send(c.NewReply(&clientLogin, loginFields...))

	// Send user access privs so client UI knows how to behave. As on the original servers, a
	// client that is yet to agree is sent them after the reply to its 121 Agreed.
	if !c.awaitingAgreement {
		c.Send(NewTransaction(hotline.TranUserAccess, c.ID, hotline.NewField(hotline.FieldUserAccess, c.AccessBytes())))
	}

	// Accounts with AccessNoAgreement do not receive the server agreement on login.  The behavior is different between
	// client versions.  For 1.2.3 client, we do not send TranShowAgreement.  For other client versions, we send
	// TranShowAgreement but with the NoServerAgreement field set to 1.
	if c.Authorize(hotline.AccessNoAgreement) {
		// A client that sent no version uses the 1.2.3 login behavior
		if !c.oldClient() {
			c.Send(NewTransaction(hotline.TranShowAgreement, c.ID, hotline.NewField(hotline.FieldNoServerAgreement, []byte{0, 1})))
		}
	} else {
		// Prefer a snapshot read: the Agreement is shared across all connections, so the stateful
		// Seek+ReadAll below races when clients log in concurrently.  Implementations that expose
		// AgreementBytes return a private copy safely.
		var data []byte
		if ab, ok := c.Server.Agreement.(interface{ AgreementBytes() []byte }); ok {
			data = ab.AgreementBytes()
		} else {
			_, _ = c.Server.Agreement.Seek(0, 0)
			data, _ = io.ReadAll(c.Server.Agreement)
		}

		// A field holds 64 KiB; a longer agreement is cut at a line ending.
		data, cut := fitFieldText(data, nil)
		if cut {
			s.agreementCut.Do(func() {
				s.Logger.Warn("The agreement is longer than a client can be sent; it is shown cut short",
					"limit_bytes", maxFieldData)
			})
		}

		c.Send(NewTransaction(hotline.TranShowAgreement, c.ID, hotline.NewField(hotline.FieldData, data)))
	}

	// A client that is let straight in is using the 1.2.3 login flow and not the 1.5+ flow.
	if userName := c.GetUserName(); !c.awaitingAgreement {
		c.Logger.Info("Session ready", "name", string(userName))

		if s.Presence != nil {
			s.Presence.UserRenamed(login, "", string(userName), ipAddr)
		}

		for _, t := range c.userChangeNotices(true) {
			s.Send(t)
		}
	}

	c.Server.Stats.Increment(StatConnectionCounter, StatCurrentlyConnected)
	defer c.Server.Stats.Decrement(StatCurrentlyConnected)

	c.Server.Stats.Max(StatConnectionPeak, len(s.ClientMgr.List()))

	// Scan for new transactions and handle them as they come in.
	log.stage = "session"
	var flood floodCounter
	for scanner.Scan() {
		// A request that waited behind the one that ended the session is not acted on: the
		// session is in no list any more, and others would be told of a user who is gone.
		if c.disconnected.Load() {
			log.reason = "disconnected"
			return nil
		}
		// Copy the scanner bytes to a new slice to it to avoid a data race when the scanner re-uses the buffer.
		tmpBuf := make([]byte, len(scanner.Bytes()))
		copy(tmpBuf, scanner.Bytes())

		var t Transaction
		if err := c.decodeRequest(&t, tmpBuf); err != nil {
			return fmt.Errorf("decode request: %w: %w", errInvalidTransaction, err)
		}

		log.requests++
		if flood.exceededAtLimit(time.Now(), s.liveConfig().MaxTransactionsPerMinute) {
			log.reason = "transaction_flood"
			s.banForFlooding(c, flood.limit)
			return nil
		}
		// Before 121 Agreed, let handleTransaction ignore replies and give a second
		// login the usual unknown-transaction reply. Hang up without an answer on
		// any other request, as Hotline Server 1.9.1 does.
		if !c.isPresent() && !t.IsReply && t.Type != hotline.TranAgreed && t.Type != hotline.TranLogin {
			log.reason = "request_before_agreed"
			c.Logger.Info("Hanging up on a request before Agreed", "transaction_type", uint16(t.Type))
			return nil
		}
		if c.handleTransaction(t) {
			log.handled++
		}
	}
	if err := reader.scanError(scanner); err != nil {
		return fmt.Errorf("read request: %w: %w", errTransactionRead, err)
	}
	return nil
}

// maxRequestSize is the largest transaction, in bytes including its header, that the server reads
// from a client. A client that sends a larger one is disconnected, and the close is logged with
// the reason transaction_too_large. It also bounds the parts held of requests that a client has
// begun and not finished: see newRequestAssembler.
//
// Client requests are small: the largest in practice is a news article or message board post.
// File contents travel over the separate transfer connection, which this does not limit.
const maxRequestSize = 64 << 10

var errFileTransferRequest = errors.New("error reading file transfer")
var errFileTransferReference = errors.New("invalid transaction ID")

// HTXF has no separate upload acknowledgement. A clean EOF tells the
// sender that the upload finished, even if its writes were buffered before
// we rejected it. Reset TCP on failure, bypassing TLS's clean close_notify.
func abortUpload(rwc io.ReadWriter) {
	if conn, ok := rwc.(*tls.Conn); ok {
		rwc = conn.NetConn()
	}
	if tcp, ok := rwc.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	if conn, ok := rwc.(io.Closer); ok {
		_ = conn.Close()
	}
}

// handleFileTransfer receives a client net.Conn from the file transfer server, performs the requested transfer type, then closes the connection
func (s *Server) handleFileTransfer(ctx context.Context, rwc io.ReadWriter) (err error) {
	defer dontPanic(s.Logger)

	// The transfer header has its own deadline, independent of later reads.
	setReadTimeout(rwc, s.transferHeaderTimeoutOrDefault())
	b := make([]byte, hotline.TransferHeaderSize)
	if _, err := io.ReadFull(rwc, b); err != nil {
		return fmt.Errorf("%w: %w", errFileTransferRequest, err)
	}
	var header hotline.TransferHeader
	if err := header.UnmarshalBinary(b); err != nil {
		return fmt.Errorf("%w: %w", errFileTransferRequest, err)
	}
	flags := binary.BigEndian.Uint32(b[12:])
	if flags&(hotline.TransferSize64|hotline.TransferResume) == 0 {
		setReadTimeout(rwc, 0)
	}

	// Claiming removes the pending transfer, so a reference number works for one connection only.
	// The number is left out of the error: a rejected number can never be used again.
	fileTransfer, err := s.FileTransferMgr.Claim(header.RefNum)
	if err != nil {
		// An expired reference may belong to an upload already in flight.
		// Preserve the clean close for a classic download (zero length).
		if header.DataSize != 0 || flags&hotline.TransferLargeFile != 0 {
			abortUpload(rwc)
		}
		return fmt.Errorf("%w: %w", errFileTransferReference, err)
	}

	upload := fileTransfer.Type == FileUpload || fileTransfer.Type == FolderUpload

	// As on the original servers, a connection that says it is for a folder gets nothing of a
	// transfer that is not one, and is closed.
	if header.Type == hotline.TransferTypeFolder && fileTransfer.Type != FolderDownload && fileTransfer.Type != FolderUpload {
		s.downloadQueue().Release(fileTransfer)
		s.FileTransferMgr.Done(fileTransfer)
		return fmt.Errorf("%w: a folder transfer asked for with the number of a %v", errFileTransferRequest, fileTransfer.Type)
	}

	// Hotline Server 1.9.1 sends the banner only to a connection that says it is for a banner.
	// Here one that says it is for a file gets it too: some clients, such as Hotline for macOS,
	// leave the type 0 for every transfer, and the reference number says what the transfer is.

	defer func() {
		// The transfer stays in the user's info until its connection closes, as on the original
		// servers, where a download that has been sent is listed at 100% while the client reads.
		defer s.FileTransferMgr.Done(fileTransfer)
		// Free the download slot now rather than after the close delay below.
		s.downloadQueue().Release(fileTransfer)

		if err != nil && upload {
			abortUpload(rwc)
			return
		}

		// Wait a few seconds before closing the connection: this is a workaround for problems
		// observed with Windows clients where the client must initiate close of the TCP connection before
		// the server does.
		// The wait ends as soon as the client does close, so that a finished transfer leaves the
		// user's info then. It is skipped during shutdown, when it would only delay process exit,
		// and for a cancelled download, whose connection is already closed.
		closed := make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, rwc) // ends when either side closes the connection
			close(closed)
		}()
		select {
		case <-ctx.Done():
		case <-fileTransfer.cancelled():
		case <-closed:
		case <-time.After(3 * time.Second):
		}
	}()

	// Cancelling a transfer closes its connection, which interrupts a read or write under way.
	if fileTransfer.ctx != nil {
		stop := context.AfterFunc(fileTransfer.ctx, func() {
			if upload {
				abortUpload(rwc)
			} else if c, ok := rwc.(io.Closer); ok {
				_ = c.Close()
			}
		})
		defer func() {
			// Report the cause rather than the I/O error it led to.
			if !stop() {
				err = context.Cause(fileTransfer.ctx)
			}
		}()
	}

	// Disconnect drops a session's pending transfers, but one may be claimed just before that.
	// Comparing pointers also rejects a newer session that reused the client ID.
	if s.ClientMgr.Get(fileTransfer.ClientConn.ID) != fileTransfer.ClientConn {
		return fmt.Errorf("%w: %w", errFileTransferReference, ErrTransferOwnerGone)
	}

	// The extension follows the base header. Check the owner and negotiation
	// first, and keep the header deadline until the last length byte arrives.
	if err := fileTransfer.readExtensions(rwc, flags, header.DataSize); err != nil {
		return fmt.Errorf("%w: %w", errFileTransferRequest, err)
	}
	if flags&(hotline.TransferSize64|hotline.TransferResume) != 0 {
		setReadTimeout(rwc, 0)
	}

	// A queued download keeps its connection open, sending nothing, until it gets a slot. Its
	// owner learns its position from Download Info transactions on the session connection.
	if err := s.downloadQueue().Wait(ctx, fileTransfer); err != nil {
		return fmt.Errorf("wait for download slot: %w", err)
	}
	// The wait can be long; a session kicked or banned meanwhile gets nothing.
	if s.ClientMgr.Get(fileTransfer.ClientConn.ID) != fileTransfer.ClientConn {
		return fmt.Errorf("%w: %w", errFileTransferReference, ErrTransferOwnerGone)
	}

	var remoteAddr string
	if rc, ok := ctx.Value(contextKeyReq).(requestCtx); ok {
		remoteAddr = rc.remoteAddr
	}
	rLogger := s.Logger.With(
		"remote_addr", remoteAddr,
		"login", fileTransfer.ClientConn.GetAccount().Login,
		"Name", string(fileTransfer.ClientConn.GetUserName()),
	)

	fullPath, err := ReadPath(fileTransfer.FileRoot, fileTransfer.FilePath, fileTransfer.FileName, s.TextDecoder)
	if err != nil {
		return err
	}

	switch fileTransfer.Type {
	case BannerDownload:
		if _, err := io.Copy(rwc, bytes.NewReader(fileTransfer.bannerData)); err != nil {
			return fmt.Errorf("banner download: %w", err)
		}
	case FileDownload:
		s.Stats.Increment(StatDownloadCounter, StatDownloadsInProgress)
		defer func() {
			s.Stats.Decrement(StatDownloadsInProgress)
		}()

		err = DownloadHandler(rwc, fullPath, fileTransfer, s.FS, rLogger, true)
		if err != nil {
			return fmt.Errorf("file download: %w", err)
		}

	case FileUpload:
		s.Stats.Increment(StatUploadCounter, StatUploadsInProgress)
		defer func() {
			s.Stats.Decrement(StatUploadsInProgress)
		}()
		end, ok := s.uploads.begin(fullPath)
		if !ok {
			return fmt.Errorf("file upload: %w: %s", errUploadRunning, fullPath)
		}
		defer end()

		err = UploadHandler(newIdleReadWriter(rwc), fullPath, fileTransfer, s.FS, rLogger, s.Config.PreserveResourceForks)
		if err != nil {
			return fmt.Errorf("file upload: %w", err)
		}

	case FolderDownload:
		s.Stats.Increment(StatDownloadCounter, StatDownloadsInProgress)
		defer func() {
			s.Stats.Decrement(StatDownloadsInProgress)
		}()

		err = DownloadFolderHandler(newIdleReadWriter(rwc), fullPath, fileTransfer, s.FS, rLogger, s.Config.PreserveResourceForks)
		if err != nil {
			return fmt.Errorf("folder download: %w", err)
		}

	case FolderUpload:
		s.Stats.Increment(StatUploadCounter, StatUploadsInProgress)
		defer func() {
			s.Stats.Decrement(StatUploadsInProgress)
		}()
		end, ok := s.uploads.begin(fullPath)
		if !ok {
			return fmt.Errorf("folder upload: %w: %s", errUploadRunning, fullPath)
		}
		defer end()

		size, _ := fileTransfer.length()
		rLogger.Info(
			"Folder upload started",
			"dstPath", fullPath,
			"TransferSize", size, // 0 when the client gave none
			"FolderItemCount", fileTransfer.FolderItemCount,
		)

		err = UploadFolderHandler(newIdleReadWriter(rwc), fullPath, fileTransfer, s.FS, rLogger, s.Config.PreserveResourceForks)
		if err != nil {
			return fmt.Errorf("folder upload: %w", err)
		}
	}
	return nil
}

// presentClients returns the clients whose users are present, sorted by ID. ClientMgr also lists
// those who have logged in but not yet accepted the agreement. As on the original server, others
// don't see them and they receive nothing meant for everyone.
func (s *Server) presentClients() []*ClientConn {
	var present []*ClientConn
	for _, c := range s.ClientMgr.List() {
		if c.isPresent() {
			present = append(present, c)
		}
	}
	return present
}

// listedClients is the public roster used by Hotline clients and tracker registrations.
func (s *Server) listedClients() []*ClientConn {
	var listed []*ClientConn
	for _, c := range s.ClientMgr.List() {
		if c.isListed() {
			listed = append(listed, c)
		}
	}
	return listed
}

// presentClient returns the client with the given ID if its user is present, and otherwise nil.
func (s *Server) presentClient(id hotline.ClientID) *ClientConn {
	if c := s.ClientMgr.Get(id); c != nil && c.isPresent() {
		return c
	}
	return nil
}

// SendAll sends a transaction to every logged in client, present or not.
func (s *Server) SendAll(t hotline.TranType, fields ...hotline.Field) {
	for _, c := range s.ClientMgr.List() {
		c.Send(NewTransaction(t, c.ID, fields...))
	}
}

// Shutdown sends msg to all connected clients and stops ListenAndServe, which force-closes any
// remaining connections and waits for their goroutines to finish.
func (s *Server) Shutdown(msg []byte) {
	s.Logger.Info("Shutdown signal received")
	s.SendAll(hotline.TranDisconnectMsg, hotline.NewField(hotline.FieldData, msg))

	// Give the client writer goroutines a moment to flush the disconnect message.
	time.Sleep(3 * time.Second)

	s.initShutdownCh()
	s.shutdownOnce.Do(func() { close(s.shutdownCh) })
}
