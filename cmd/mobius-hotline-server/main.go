package main

import (
	"context"
	"crypto/tls"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sync"
	"syscall"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jhalter/hotline"
	"github.com/jhalter/mobius/internal/mobius"
	"github.com/oleksandr/bonjour"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
)

//go:embed mobius/config
var cfgTemplate embed.FS

// Values swapped in by go-releaser at build time
var (
	version = "dev"
	commit  = "none"
)

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT, os.Interrupt)

	netInterface := flag.String("interface", "", "IP addr of interface to listen on.  Defaults to all interfaces.")
	basePort := flag.Int("bind", 5500, "Base Hotline server port.  File transfer port is base port + 1.")
	apiAddr := flag.String("api-addr", "", "Enable HTTP API endpoint on address and port")
	apiKey := flag.String("api-key", "", "API key required for HTTP API authentication")
	redisAddr := flag.String("redis-addr", "", "Redis server address for API features")
	redisPassword := flag.String("redis-password", "", "Redis password, if required")
	redisDB := flag.Int("redis-db", 0, "Redis DB number, defaults to 0")
	configDir := flag.String("config", findConfigPath(), "Path to config root")
	printVersion := flag.Bool("version", false, "Print version and exit")
	logLevel := flag.String("log-level", "info", "Log level")
	logFile := flag.String("log-file", "", "Path to log file")
	init := flag.Bool("init", false, "Populate the config dir with default configuration")
	tlsCert := flag.String("tls-cert", "", "Path to TLS certificate file")
	tlsKey := flag.String("tls-key", "", "Path to TLS key file")
	tlsPort := flag.Int("tls-port", 5600, "Base TLS port. TLS file transfer port is base + 1.")
	fileStoreBackend := flag.String("file-store", "os", "File library storage backend: os (default), memory, or r2 (Cloudflare R2, configured via R2_* env vars)")

	flag.Parse()

	if *printVersion {
		fmt.Printf("mobius-hotline-server version %s, commit %s\n", version, commit)
		os.Exit(0)
	}

	logs := mobius.NewServerLog(*logLevel, *logFile)
	slogger := logs.Logger

	// It's important for Windows compatibility to use path.Join and not filepath.Join for the config dir initialization.
	// https://github.com/golang/go/issues/44305
	if *init {
		if _, err := os.Stat(path.Join(*configDir, "/config.yaml")); os.IsNotExist(err) {
			if err := os.MkdirAll(*configDir, 0750); err != nil {
				slogger.Error("Error creating config dir", "err", err)
				os.Exit(1)
			}
			if err := copyDir(path.Join("mobius", "config"), *configDir); err != nil {
				slogger.Error("Error copying config dir", "err", err)
				os.Exit(1)
			}
			slogger.Info("Config dir initialized", "config", *configDir)
		} else {
			slogger.Info("Existing config dir found.  Skipping initialization.")
		}
	}

	config, err := mobius.LoadConfig(path.Join(*configDir, "config.yaml"))
	if err != nil {
		slogger.Error("Error loading config", "err", err)
		os.Exit(1)
	}

	// reloaders collects components reloaded on SIGHUP or via the reload API endpoint.
	var reloaders []namedReloader
	var tlsConfig *tls.Config
	if *tlsCert != "" && *tlsKey != "" {
		certificates, err := mobius.NewCertificateManager(*tlsCert, *tlsKey, slogger)
		if err != nil {
			slogger.Error("Error loading TLS certificate", "err", err)
			os.Exit(1)
		}
		// Leave Certificates empty so GetCertificate also runs for clients without SNI.
		tlsConfig = &tls.Config{GetCertificate: certificates.GetCertificate}
		reloaders = append(reloaders, namedReloader{"TLS certificate", certificates})
	}

	opts := []mobius.Option{
		mobius.WithInterface(*netInterface),
		mobius.WithLogger(slogger),
		mobius.WithPort(*basePort),
	}
	if tlsConfig != nil {
		opts = append(opts, mobius.WithTLS(tlsConfig, *tlsPort))
	}

	// Select the file library storage backend. This is the seam a future object-store backend
	// (e.g. Cloudflare R2 / S3) slots into, mirroring the Redis-vs-file selection below: build
	// the concrete FileStore and pass it via hotline.WithFileStore.
	switch *fileStoreBackend {
	case "os", "":
		// Default OSFileStore is set by NewServer. Unlike object stores, it needs both global and
		// per-account relative FileRoot values resolved against the config directory.
		fileRootBase := *configDir
		accountFileRootResolver := func(fileRoot string) string {
			return resolveOSFileRoot(fileRootBase, fileRoot)
		}
		config.FileRoot = resolveOSFileRoot(fileRootBase, config.FileRoot)
		opts = append(opts, mobius.WithAccountFileRootResolver(accountFileRootResolver))
	case "memory":
		opts = append(opts, mobius.WithFileStore(mobius.NewMemFileStore()))
		slogger.Warn("Using in-memory file store; uploaded files are not persisted")
		warnAbsoluteFileRoot(slogger, config.FileRoot)
	case "r2":
		r2Store, err := newR2FileStore(ctx)
		if err != nil {
			slogger.Error("Error configuring Cloudflare R2 file store", "err", err)
			os.Exit(1)
		}
		opts = append(opts, mobius.WithFileStore(r2Store))
		slogger.Info("Using Cloudflare R2 file store", "bucket", os.Getenv("R2_BUCKET"))
		warnAbsoluteFileRoot(slogger, config.FileRoot)
	default:
		slogger.Error("Unknown file-store backend", "backend", *fileStoreBackend)
		os.Exit(1)
	}

	// Select the ban list and presence backends: Redis if configured, otherwise file-based. This
	// runs before NewServer so the presence tracker can be supplied via WithPresenceTracker.
	var onlineLister mobius.OnlineLister
	var banList mobius.BanMgr
	if *redisAddr != "" {
		redisClient := redis.NewClient(&redis.Options{
			Addr:     *redisAddr,
			Password: *redisPassword,
			DB:       *redisDB,
		})

		// Verify Redis connection
		if err := redisClient.Ping(ctx).Err(); err != nil {
			slogger.Error("Error connecting to Redis", "err", err)
			os.Exit(1)
		}

		presence := mobius.NewRedisPresenceTracker(redisClient, slogger)
		// Discard stale online state from a previous run.
		if err := presence.Clear(ctx); err != nil {
			slogger.Warn("Failed to clear online users in Redis", "err", err)
		}
		opts = append(opts, mobius.WithPresenceTracker(presence))
		onlineLister = presence

		banList, err = mobius.NewRedisBanMgr(redisClient, slogger)
		if err != nil {
			slogger.Error("Error loading Redis bans", "err", err)
			os.Exit(1)
		}
		slogger.Debug("Using Redis for ban management", "addr", *redisAddr)
	} else {
		banFile, err := mobius.NewBanFile(path.Join(*configDir, "Banlist.yaml"))
		if err != nil {
			slogger.Error("Error loading ban list", "err", err)
			os.Exit(1)
		}
		banList = banFile
		// The Redis-backed ban list needs no reload, so only the file-backed one registers.
		reloaders = append(reloaders, namedReloader{"ban list", banFile})
	}

	// The config is passed by value, so this must come after the file-store backend selection
	// above, which resolves config.FileRoot for the chosen backend.
	opts = append(opts, mobius.WithConfig(*config))

	srv, err := mobius.NewServer(opts...)
	if err != nil {
		slogger.Error("Error starting server", "err", err)
		os.Exit(1)
	}
	srv.BanList = banList

	messageBoard, err := mobius.NewFlatNews(path.Join(*configDir, "MessageBoard.txt"))
	if err != nil {
		slogger.Error("Error loading message board", "err", err)
		os.Exit(1)
	}
	srv.MessageBoard = messageBoard
	reloaders = append(reloaders, namedReloader{"message board", messageBoard})

	news, err := loadThreadedNews(*configDir, srv)
	if err != nil {
		slogger.Error("Error loading news", "err", err)
		os.Exit(1)
	}

	srv.AccountManager, err = mobius.NewYAMLAccountManager(path.Join(*configDir, "Users/"))
	if err != nil {
		slogger.Error("Error loading accounts", "err", err)
		os.Exit(1)
	}
	warnDefaultAdminPassword(slogger, srv.AccountManager.Get(defaultAdminLogin))

	agreement, err := mobius.NewAgreement(*configDir, "\r")
	if err != nil {
		slogger.Error("Error loading agreement", "err", err)
		os.Exit(1)
	}
	srv.Agreement = agreement
	reloaders = append(reloaders, namedReloader{"agreement", agreement})

	plan := &reloadPlan{
		files: reloaders, logger: slogger, configDir: *configDir,
		server: srv, news: news, banners: loadBanners(*configDir, srv),
	}
	reloadFunc := plan.run

	if *apiAddr != "" {
		sh := mobius.NewAPIServer(srv, onlineLister, reloadFunc, slogger, *apiKey)
		go sh.Serve(*apiAddr)
	}

	go func() {
		for {
			sig := <-sigChan
			switch sig {
			case syscall.SIGHUP:
				slogger.Info("SIGHUP received.  Reloading configuration.")

				reloadFunc()
			default:
				// Restore default signal handling first, so a second signal kills the process
				// immediately instead of waiting out the graceful shutdown.
				signal.Stop(sigChan)

				// Broadcast a goodbye message to connected clients, then stop ListenAndServe,
				// which unblocks main for a clean exit.  Shutdown waits a few seconds so client
				// writers can flush the message before connections are force-closed.
				srv.Shutdown([]byte("Server is shutting down."))
			}

		}
	}()

	logs.Startup(srv, version, *configDir)

	// Assign functions to handle specific Hotline transaction types
	mobius.RegisterHandlers(srv)

	if srv.Config.EnableBonjour {
		txtRecords := []string{"txtv=1", "app=hotline"}
		if srv.TLSConfig != nil {
			txtRecords = append(txtRecords, fmt.Sprintf("tlsport=%d", srv.TLSPort))
		}
		s, err := bonjour.Register(srv.Config.Name, "_hotline._tcp", "", *basePort, txtRecords, nil)
		if err != nil {
			slogger.Error("Error registering Hotline server with Bonjour", "err", err)
		}
		defer s.Shutdown()
	}

	// Serve Hotline requests until shutdown is requested via signal, the shutdown API, or a
	// server error.
	if err := srv.ListenAndServe(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slogger.Error("Server error", "err", err)
		os.Exit(1)
	}

	slogger.Info("Server shut down")
}

// namedReloader pairs a Reloader with a human-readable name for reload error logging.
type namedReloader struct {
	name     string
	reloader mobius.Reloader
}

// API requests and SIGHUP share one plan. Serialize whole attempts so a slow
// reload cannot publish an older configuration after a newer one.
type reloadPlan struct {
	mu        sync.Mutex
	logger    *slog.Logger
	files     []namedReloader
	configDir string
	server    *mobius.Server
	news      *mobius.FeedNewsManager
	banners   *mobius.BannerReloader
}

func (p *reloadPlan) run() mobius.ReloadResults {
	p.mu.Lock()
	defer p.mu.Unlock()
	results := mobius.ReloadResults{}
	record := func(name string, err error) {
		results[name] = err == nil
		if err != nil {
			p.logger.Error("Error reloading "+name, "err", err)
		}
	}
	// File-backed components (especially TLS) remain independent of config.yaml.
	for _, item := range p.files {
		record(item.name, item.reloader.Reload())
	}
	if p.server == nil {
		return results
	}
	cfg, err := mobius.LoadConfig(path.Join(p.configDir, "config.yaml"))
	record("settings", err)
	if err != nil {
		results["threaded news"], results["banner"] = false, false
		return results
	}
	p.server.ApplyLiveConfig(cfg)
	record("threaded news", p.news.ReloadFeeds(cfg.NewsFeeds))
	record("banner", p.banners.ReloadConfig(cfg))
	return results
}

// Install the feed manager even when the first mapping will be added by reload.
func loadThreadedNews(configDir string, srv *mobius.Server) (*mobius.FeedNewsManager, error) {
	base, err := mobius.NewThreadedNewsYAML(path.Join(configDir, "ThreadedNews.yaml"))
	if err != nil {
		return nil, err
	}
	news, err := mobius.NewFeedNewsManager(base, srv.Config.NewsFeeds, srv.Logger, "mobius-hotline-server/"+version, srv.Config.Encoding)
	if err != nil {
		return nil, err
	}
	srv.ThreadedNewsMgr = news
	return news, nil
}

// loadBanners uses the embedded GIF on startup if an upgraded configuration
// points to a missing banner. Keep retrying the configured paths on reload.
func loadBanners(configDir string, srv *mobius.Server) *mobius.BannerReloader {
	loader := mobius.NewBannerReloader(configDir, srv)
	if err := loader.Reload(); err != nil {
		srv.Logger.Warn("Unable to load configured banner, using default banner.gif", "err", err)
		data, err := cfgTemplate.ReadFile("mobius/config/banner.gif")
		if err != nil {
			srv.Logger.Warn("Unable to load embedded banner", "err", err)
			return loader
		}
		loader.SetBanner(mobius.BannerImage{Data: data, TypeCode: "GIFf"})
	}
	return loader
}

// warnAbsoluteFileRoot flags an absolute FileRoot when an object-store backend is selected: the
// path is used verbatim as the key namespace, so host filesystem layout would leak into every key.
func warnAbsoluteFileRoot(logger *slog.Logger, fileRoot string) {
	if filepath.IsAbs(fileRoot) {
		logger.Warn("FileRoot is an absolute path; object keys will embed it verbatim. Use a relative FileRoot for host-independent keys.", "FileRoot", fileRoot)
	}
}

// defaultAdminLogin and defaultAdminPassword are the credentials of the admin account in the
// config template that -init copies.
const (
	defaultAdminLogin    = "admin"
	defaultAdminPassword = "admin"
)

// warnDefaultAdminPassword flags an admin account that still has the template's password, which
// anyone who has read the README can log in with.
func warnDefaultAdminPassword(logger *slog.Logger, admin *mobius.Account) {
	if admin == nil {
		return
	}
	// Stored hashes are of the password as clients send it, obfuscated by Obfuscate.
	if bcrypt.CompareHashAndPassword([]byte(admin.Password), hotline.Obfuscate([]byte(defaultAdminPassword))) == nil {
		logger.Warn("The admin account still has the default password. Change it before exposing this server.", "login", admin.Login)
	}
}

func resolveOSFileRoot(configDir, fileRoot string) string {
	if filepath.IsAbs(fileRoot) {
		return fileRoot
	}

	return filepath.Join(configDir, fileRoot)
}

// findConfigPath searches for an existing config directory from the predefined search order.
// Returns the first directory that exists, or falls back to "config" as the default.
func findConfigPath() string {
	for _, cfgPath := range mobius.ConfigSearchOrder {
		if info, err := os.Stat(cfgPath); err == nil && info.IsDir() {
			return cfgPath
		}
	}

	// Default fallback - will be created by --init flag if needed
	return "config"
}

// copyDir recursively copies a directory tree from embedded filesystem to local filesystem.
func copyDir(src, dst string) error {
	return copyDirRecursive(src, dst)
}

// copyDirRecursive handles the recursive copying logic.
func copyDirRecursive(src, dst string) error {
	entries, err := cfgTemplate.ReadDir(src)
	if err != nil {
		return fmt.Errorf("failed to read source directory %s: %w", src, err)
	}

	for _, entry := range entries {
		srcPath := path.Join(src, entry.Name())
		dstPath := path.Join(dst, entry.Name())

		if entry.IsDir() {
			// Create directory with proper permissions
			if err := os.MkdirAll(dstPath, 0755); err != nil {
				return fmt.Errorf("failed to create directory %s: %w", dstPath, err)
			}

			// Recursively copy subdirectory
			if err := copyDirRecursive(srcPath, dstPath); err != nil {
				return fmt.Errorf("failed to copy subdirectory %s: %w", srcPath, err)
			}
		} else {
			// Copy file
			if err := copyFile(srcPath, dstPath); err != nil {
				return fmt.Errorf("failed to copy file %s to %s: %w", srcPath, dstPath, err)
			}
		}
	}

	return nil
}

// newR2FileStore builds a Cloudflare R2-backed file store from R2_* environment variables.
//
// Required: R2_BUCKET and credentials (R2_ACCESS_KEY_ID + R2_SECRET_ACCESS_KEY), plus the endpoint,
// given either as R2_ACCOUNT_ID (from which the standard R2 endpoint is derived) or as an explicit
// R2_ENDPOINT. Optional: R2_PREFIX (a key prefix within the bucket) and R2_STAGING_DIR (local temp
// dir for in-progress .incomplete uploads; defaults to <os.TempDir>/mobius-uploads).
func newR2FileStore(ctx context.Context) (mobius.FileStore, error) {
	bucket := os.Getenv("R2_BUCKET")
	accessKey := os.Getenv("R2_ACCESS_KEY_ID")
	secretKey := os.Getenv("R2_SECRET_ACCESS_KEY")
	if bucket == "" || accessKey == "" || secretKey == "" {
		return nil, errors.New("R2_BUCKET, R2_ACCESS_KEY_ID, and R2_SECRET_ACCESS_KEY must be set")
	}

	endpoint := os.Getenv("R2_ENDPOINT")
	if endpoint == "" {
		accountID := os.Getenv("R2_ACCOUNT_ID")
		if accountID == "" {
			return nil, errors.New("either R2_ENDPOINT or R2_ACCOUNT_ID must be set")
		}
		endpoint = fmt.Sprintf("https://%s.r2.cloudflarestorage.com", accountID)
	}

	stagingDir := os.Getenv("R2_STAGING_DIR")
	if stagingDir == "" {
		stagingDir = filepath.Join(os.TempDir(), "mobius-uploads")
	}

	cfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion("auto"),
		awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("load AWS config: %w", err)
	}

	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = &endpoint
	})

	return mobius.NewR2FileStore(client, bucket, os.Getenv("R2_PREFIX"), stagingDir), nil
}

// copyFile copies a single file from embedded filesystem to local filesystem.
func copyFile(src, dst string) error {
	srcFile, err := cfgTemplate.Open(src)
	if err != nil {
		return fmt.Errorf("failed to open source file: %w", err)
	}
	defer func() { _ = srcFile.Close() }()

	dstFile, err := os.Create(dst)
	if err != nil {
		return fmt.Errorf("failed to create destination file: %w", err)
	}
	defer func() { _ = dstFile.Close() }()

	if _, err := io.Copy(dstFile, srcFile); err != nil {
		return fmt.Errorf("failed to copy file contents: %w", err)
	}

	return nil
}
