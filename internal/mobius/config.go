package mobius

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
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
	config := Config{MaxTransactionsPerMinute: defaultMaxTransactionsPerMinute}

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

	validate := validator.New()
	if err = validate.RegisterValidation("bannerext", func(fl validator.FieldLevel) bool {
		filename := fl.Field().String()
		if filename == "" {
			return true // Allow empty since BannerFile is optional
		}
		return isBannerFilename(filename)
	}); err != nil {
		return nil, fmt.Errorf("register validation: %v", err)
	}
	if err = validate.Struct(config); err != nil {
		// Check if this is a BannerFile validation error and provide a better message
		if validationErrs, ok := err.(validator.ValidationErrors); ok {
			for _, fieldErr := range validationErrs {
				if fieldErr.Field() == "BannerFile" && fieldErr.Tag() == "bannerext" {
					return nil, fmt.Errorf("BannerFile must have a .jpg, .jpeg, or .gif extension (got: %s)", config.BannerFile)
				}
			}
		}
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

type Config struct {
	Name                      string           `yaml:"Name" validate:"required,max=50"`                    // Name used for Tracker registration
	Description               string           `yaml:"Description" validate:"required,max=200"`            // Description used for Tracker registration
	BannerFile                string           `yaml:"BannerFile" validate:"omitempty,bannerext"`          // Path to Banner jpg or gif
	BannerDirectory           string           `yaml:"BannerDirectory"`                                    // Optional local directory of banners, selected per session
	BannerURL                 string           `yaml:"BannerURL"`                                          // Optional web page that clicking the banner opens
	FileRoot                  string           `yaml:"FileRoot" validate:"required"`                       // Path to Files
	EnableTrackerRegistration bool             `yaml:"EnableTrackerRegistration"`                          // Toggle Tracker Registration
	Trackers                  []string         `yaml:"Trackers" validate:"dive,hostname_port"`             // List of trackers that the server should register with
	NewsDelimiter             string           `yaml:"NewsDelimiter"`                                      // String used to separate news posts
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
