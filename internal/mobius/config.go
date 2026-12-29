package mobius

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-playground/validator/v10"
	"gopkg.in/yaml.v3"
)

var ConfigSearchOrder = []string{
	"config",
	"/usr/local/var/mobius/config",
	"/opt/homebrew/var/mobius/config",
}

func LoadConfig(path string) (*Config, error) {
	// Settings whose default is not the zero value; the file overrides them.
	config := Config{
		EnableFileSearch:         true,
		MaxTransactionsPerMinute: defaultMaxTransactionsPerMinute,
	}

	yamlFile, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read file: %v", err)
	}

	if err := yaml.Unmarshal(yamlFile, &config); err != nil {
		return nil, fmt.Errorf("unmarshal YAML: %v", err)
	}

	if err := normalizeNewsFeedConfig(&config); err != nil {
		return nil, err
	}
	if err := validateBannerURL(config.BannerURL); err != nil {
		return nil, err
	}

	for i, pattern := range config.IgnoreFiles {
		if _, err := regexp.Compile(pattern); err != nil {
			return nil, fmt.Errorf("IgnoreFiles[%d]: %w", i, err)
		}
	}
	// Validate the address without treating a tracker password as part of the port.
	check := validator.New()
	for i, tracker := range config.Trackers {
		if err := check.Var(trackerDialAddr(tracker), "hostname_port"); err != nil {
			return nil, fmt.Errorf("invalid Trackers[%d]: expected host:port or host:port:password", i)
		}
	}
	if err := check.Struct(config); err != nil {
		return nil, fmt.Errorf("validate config: %v", err)
	}

	// FileRoot is returned verbatim: it is a path within the selected file store's namespace, so
	// only the caller knows how to resolve it (e.g. against the config dir for the OS backend).
	return &config, nil
}

// maxBannerURLLength is the longest string that classic clients, which use Pascal strings, can hold.
const maxBannerURLLength = 255

// validateBannerURL accepts an empty URL, or an absolute HTTP or HTTPS one that needs no text
// encoding to send to clients.
func validateBannerURL(s string) error {
	if s == "" {
		return nil
	}
	if len(s) > maxBannerURLLength {
		return fmt.Errorf("BannerURL must be at most %d characters", maxBannerURLLength)
	}
	if strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r >= 0x7f }) {
		return errors.New("BannerURL must contain only printable ASCII characters, without spaces; percent-encode others")
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("BannerURL must be an absolute HTTP or HTTPS URL")
	}
	return nil
}

func normalizeNewsFeedConfig(config *Config) error {
	seenPaths := make(map[string]struct{}, len(config.NewsFeeds))
	for i := range config.NewsFeeds {
		feed := &config.NewsFeeds[i]
		if len(feed.CategoryPath) == 0 {
			return fmt.Errorf("NewsFeeds[%d].CategoryPath is required", i)
		}
		for j, segment := range feed.CategoryPath {
			if segment == "" || !utf8.ValidString(segment) || strings.ContainsRune(segment, '\x00') || len(segment) > 255 {
				return fmt.Errorf("NewsFeeds[%d].CategoryPath[%d] must be non-empty valid UTF-8 without NUL bytes and at most 255 bytes", i, j)
			}
		}

		pathKey := strings.Join(feed.CategoryPath, "\x00")
		if _, exists := seenPaths[pathKey]; exists {
			return fmt.Errorf("NewsFeeds[%d].CategoryPath duplicates another news feed", i)
		}
		seenPaths[pathKey] = struct{}{}

		parsedURL, err := url.Parse(feed.URL)
		if err != nil || parsedURL.Host == "" || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
			return fmt.Errorf("NewsFeeds[%d].URL must be an absolute HTTP or HTTPS URL", i)
		}
		if parsedURL.User != nil {
			return fmt.Errorf("NewsFeeds[%d].URL must not contain credentials", i)
		}
	}

	return nil
}

// NewsFeedConfig maps an existing threaded-news category to an RSS or Atom
// feed. Feed entries are imported as ordinary articles in ThreadedNews.yaml.
type NewsFeedConfig struct {
	CategoryPath []string `yaml:"CategoryPath" validate:"required,min=1,dive,required"`
	URL          string   `yaml:"URL" validate:"required"`
}

func (c *NewsFeedConfig) UnmarshalYAML(value *yaml.Node) error {
	for i := 0; i+1 < len(value.Content); i += 2 {
		key := value.Content[i].Value
		if key != "CategoryPath" && key != "URL" {
			return fmt.Errorf("unknown NewsFeeds setting %q", key)
		}
	}
	type plainNewsFeedConfig NewsFeedConfig
	return value.Decode((*plainNewsFeedConfig)(c))
}

// RefreshInterval accepts a duration such as 5m or a bare YAML zero.
// yaml.v3 rejects unquoted integers when decoding directly into time.Duration.
type RefreshInterval time.Duration

func (i *RefreshInterval) UnmarshalText(text []byte) error {
	d, err := time.ParseDuration(string(text))
	if err != nil || d < 0 {
		return fmt.Errorf("FileSearchIndexRefreshInterval must be 0 or a positive duration such as 5m, got %q", text)
	}
	*i = RefreshInterval(d)
	return nil
}

func (i RefreshInterval) MarshalText() ([]byte, error) {
	return []byte(time.Duration(i).String()), nil
}

type Config struct {
	searchFilter                   *searchFilter   // immutable, published with the corresponding IgnoreFiles settings
	FileSearchIndexRefreshInterval RefreshInterval `yaml:"FileSearchIndexRefreshInterval"`
	EnableFileSearch               bool            `yaml:"EnableFileSearch"` // build the filename index and negotiate search at login

	Name                      string           `yaml:"Name" validate:"required,max=50"`                    // Name used for Tracker registration
	Description               string           `yaml:"Description" validate:"required,max=200"`            // Description used for Tracker registration
	BannerFile                string           `yaml:"BannerFile"`                                         // Path to Banner jpg or gif
	BannerDirectory           string           `yaml:"BannerDirectory"`                                    // Optional local directory of banners, selected per session
	BannerURL                 string           `yaml:"BannerURL"`                                          // Optional web page that clicking the banner opens
	FileRoot                  string           `yaml:"FileRoot" validate:"required"`                       // Path to Files
	EnableTrackerRegistration bool             `yaml:"EnableTrackerRegistration"`                          // Toggle Tracker Registration
	Trackers                  []string         `yaml:"Trackers"`                                           // List of trackers that the server should register with
	NewsDelimiter             string           `yaml:"NewsDelimiter"`                                      // Format string for message board posts
	NewsDateFormat            string           `yaml:"NewsDateFormat"`                                     // Go template string to customize news date format
	MaxDownloads              int              `yaml:"MaxDownloads" validate:"min=0"`                      // Global simultaneous download limit
	MaxDownloadsPerClient     int              `yaml:"MaxDownloadsPerClient" validate:"min=0"`             // Per client simultaneous download limit
	MaxConnectionsPerIP       int              `yaml:"MaxConnectionsPerIP" validate:"min=0"`               // Max connections per IP
	MaxTransactionsPerMinute  int              `yaml:"MaxTransactionsPerMinute" validate:"min=0"`          // Transactions a session may send in a minute before it is banned for flooding
	PreserveResourceForks     bool             `yaml:"PreserveResourceForks"`                              // Enable preservation of file info and resource forks in sidecar files
	IgnoreFiles               []string         `yaml:"IgnoreFiles"`                                        // List of regular expression for filtering files from the file list
	EnableBonjour             bool             `yaml:"EnableBonjour"`                                      // Enable service announcement on local network with Bonjour
	Encoding                  string           `yaml:"Encoding" validate:"omitempty,oneof=macintosh utf8"` // Encoding for filesystem names and server-generated feed news
	NewsFeeds                 []NewsFeedConfig `yaml:"NewsFeeds" validate:"dive"`                          // Existing threaded-news categories populated from remote feeds
}

// liveConfig returns an immutable snapshot. Read it once per operation so a
// reload cannot mix settings from two versions of config.yaml.
func (s *Server) liveConfig() *Config {
	if cfg := s.live.Load(); cfg != nil {
		return cfg
	}
	return &s.Config
}

// ApplyLiveConfig publishes the request settings from a validated configuration.
// File roots, codecs, storage, Bonjour and listeners retain their startup values.
// Banner images and feed mappings have their own transactional reloads.
func (s *Server) ApplyLiveConfig(cfg *Config) {
	prev := s.liveConfig()
	next := s.Config
	next.Name, next.Description = cfg.Name, cfg.Description
	next.Trackers = slices.Clone(cfg.Trackers)
	next.EnableTrackerRegistration = cfg.EnableTrackerRegistration
	next.MaxConnectionsPerIP = cfg.MaxConnectionsPerIP
	next.MaxTransactionsPerMinute = cfg.MaxTransactionsPerMinute
	next.MaxDownloads, next.MaxDownloadsPerClient = cfg.MaxDownloads, cfg.MaxDownloadsPerClient
	next.IgnoreFiles = slices.Clone(cfg.IgnoreFiles)
	next.searchFilter = prev.searchFilter
	if s.filenames != nil && !slices.Equal(prev.IgnoreFiles, next.IgnoreFiles) {
		next.searchFilter = newSearchFilter(next.IgnoreFiles)
	}
	next.NewsDateFormat, next.NewsDelimiter = cfg.NewsDateFormat, cfg.NewsDelimiter
	s.live.Store(&next)
	if s.Downloads != nil {
		s.Downloads.setLimits(next.MaxDownloads, next.MaxDownloadsPerClient)
	}
	// Wake the existing registration loop. Never wait for DNS or tracker I/O
	// in the reload handler. A pending wakeup already reads the latest values.
	if next.EnableTrackerRegistration && (!prev.EnableTrackerRegistration ||
		prev.Name != next.Name || prev.Description != next.Description || !slices.Equal(prev.Trackers, next.Trackers)) {
		select {
		case s.trackerChanged <- struct{}{}:
		default:
		}
	}
}
