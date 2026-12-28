package mobius

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jhalter/hotline"
	"golang.org/x/sync/singleflight"
	textencoding "golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
)

// FeedNewsManager refreshes configured feeds when their existing category is
// opened. Everything except ListArticles remains ordinary threaded-news
// behavior because imported entries are ordinary ThreadedNews.yaml articles.
type FeedNewsManager struct {
	base     *ThreadedNewsYAML
	feeds    map[string]*configuredNewsFeed // guarded by base.mu alongside the news tree
	logger   *slog.Logger
	fetcher  *feedFetcher
	encoding string
}

type configuredNewsFeed struct {
	config   NewsFeedConfig
	wirePath []string
	refresh  singleflight.Group
}

var _ ThreadedNewsMgr = (*FeedNewsManager)(nil)

func NewFeedNewsManager(
	base *ThreadedNewsYAML,
	feeds []NewsFeedConfig,
	logger *slog.Logger,
	userAgent string,
	clientEncoding string,
) (*FeedNewsManager, error) {
	if base == nil {
		return nil, errors.New("feed news manager requires a threaded news YAML manager")
	}
	if logger == nil {
		logger = slog.Default()
	}

	encoding := normalizedFeedEncodingName(clientEncoding)
	mappings, err := buildNewsFeeds(base, feeds, encoding)
	if err != nil {
		return nil, err
	}
	return &FeedNewsManager{
		base:     base,
		feeds:    mappings,
		logger:   logger,
		fetcher:  newFeedFetcher(userAgent),
		encoding: encoding,
	}, nil
}

func buildNewsFeeds(base *ThreadedNewsYAML, feeds []NewsFeedConfig, encoding string) (map[string]*configuredNewsFeed, error) {
	normalized := &Config{NewsFeeds: slices.Clone(feeds)}
	if err := normalizeNewsFeedConfig(normalized); err != nil {
		return nil, err
	}
	mappings := make(map[string]*configuredNewsFeed, len(feeds))
	for _, config := range normalized.NewsFeeds {
		wirePath := encodeFeedPath(config.CategoryPath, encoding)
		if err := base.validateFeedCategory(wirePath); err != nil {
			return nil, fmt.Errorf("NewsFeeds category %q: %w", strings.Join(config.CategoryPath, "/"), err)
		}
		// A category is found whatever the case of its name, so the feed is kept by the name
		// the category has: the path a client asks for is looked up the same way.
		base.mu.Lock()
		wirePath = base.storedPathLocked(wirePath)
		base.mu.Unlock()
		key := newsPathKey(wirePath)
		if _, exists := mappings[key]; exists {
			return nil, fmt.Errorf("NewsFeeds categories collide after %s encoding", encoding)
		}
		mappings[key] = &configuredNewsFeed{config: config, wirePath: wirePath}
	}
	return mappings, nil
}

// Reload publishes the news tree and its feed mappings together. Serialize the
// disk reads with posts and imports so a concurrent write cannot be lost.
func (m *FeedNewsManager) Reload() error {
	m.base.mu.Lock()
	defer m.base.mu.Unlock()

	config, err := LoadConfig(filepath.Join(filepath.Dir(m.base.filePath), "config.yaml"))
	if err != nil {
		return fmt.Errorf("config.yaml: %w", err)
	}
	return m.reloadFeedsLocked(config.NewsFeeds)
}

// ReloadFeeds uses the same validated config.yaml snapshot as other reloaders.
func (m *FeedNewsManager) ReloadFeeds(feeds []NewsFeedConfig) error {
	m.base.mu.Lock()
	defer m.base.mu.Unlock()
	return m.reloadFeedsLocked(feeds)
}

func (m *FeedNewsManager) reloadFeedsLocked(feeds []NewsFeedConfig) error {
	candidate, err := NewThreadedNewsYAML(m.base.filePath)
	if err != nil {
		return fmt.Errorf("ThreadedNews.yaml: %w", err)
	}
	// Keep the startup wire encoding even if config.yaml specifies another.
	mappings, err := buildNewsFeeds(candidate, feeds, m.encoding)
	if err != nil {
		return err
	}
	m.base.ThreadedNews = candidate.ThreadedNews
	m.feeds = mappings
	return nil
}

func (m *FeedNewsManager) ListArticles(newsPath []string) (hotline.NewsArticleList, error) {
	m.base.mu.Lock()
	key := newsPathKey(m.base.storedPathLocked(newsPath))
	feed := m.feeds[key]
	m.base.mu.Unlock()
	if feed == nil {
		return m.base.ListArticles(newsPath)
	}

	_, err, _ := feed.refresh.Do(key, func() (any, error) {
		return nil, m.refreshFeed(feed)
	})
	if err != nil {
		m.logger.Warn("Unable to refresh feed-backed news; serving local articles",
			"category", strings.Join(feed.config.CategoryPath, "/"),
			"err", err,
		)
	}
	return m.base.ListArticles(newsPath)
}

func (m *FeedNewsManager) refreshFeed(feed *configuredNewsFeed) error {
	validators, err := m.base.feedValidators(feed.wirePath, feed.config.URL)
	if err != nil {
		return err
	}
	result, err := m.fetcher.fetch(context.Background(), feed.config.URL, validators)
	if err != nil {
		return err
	}
	if result.notModified {
		return nil
	}
	if result.skippedNoIdentity > 0 {
		m.logger.Warn("Skipped feed entries without a stable identity",
			"category", strings.Join(feed.config.CategoryPath, "/"),
			"count", result.skippedNoIdentity,
		)
	}

	items := make([]normalizedFeedItem, len(result.items))
	for i, item := range result.items {
		items[i] = item
		items[i].article = encodeFeedArticle(item.article, m.encoding)
	}
	imported, err := m.importFeedArticles(feed, result.etag, result.lastModified, items)
	if err != nil {
		return err
	}
	if imported.limitReached {
		m.logger.Warn("Stopped importing feed entries at the Hotline article-list size limit",
			"category", strings.Join(feed.config.CategoryPath, "/"),
			"imported", imported.count,
		)
	}
	return nil
}

func (m *FeedNewsManager) GetArticle(newsPath []string, articleID uint32) *NewsArticle {
	return m.base.GetArticle(newsPath, articleID)
}

func (m *FeedNewsManager) DeleteArticle(newsPath []string, articleID uint32, recursive bool) error {
	return m.base.DeleteArticle(newsPath, articleID, recursive)
}

func (m *FeedNewsManager) PostArticle(newsPath []string, parentArticleID uint32, article NewsArticle) error {
	return m.base.PostArticle(newsPath, parentArticleID, article)
}

func (m *FeedNewsManager) CreateGrouping(newsPath []string, name string, itemType [2]byte) error {
	return m.base.CreateGrouping(newsPath, name, itemType)
}

func (m *FeedNewsManager) GetCategories(newsPath []string) []NewsGrouping {
	return m.base.GetCategories(newsPath)
}

func (m *FeedNewsManager) NewsItem(newsPath []string) NewsGrouping {
	return m.base.NewsItem(newsPath)
}

func (m *FeedNewsManager) DeleteNewsItem(newsPath []string) error {
	return m.base.DeleteNewsItem(newsPath)
}

func newsPathKey(path []string) string {
	return strings.Join(path, "\x00")
}

func normalizedFeedEncodingName(value string) string {
	if value == "utf8" {
		return "utf8"
	}
	return "macintosh"
}

func encodeFeedPath(path []string, clientEncoding string) []string {
	encoded := slices.Clone(path)
	for i := range encoded {
		encoded[i] = encodeFeedText(encoded[i], clientEncoding)
	}
	return encoded
}

func encodeFeedArticle(article NewsArticle, clientEncoding string) NewsArticle {
	article.Title = truncateEncodedFeedText(article.Title, maxNewsStringBytes, clientEncoding)
	article.Poster = truncateEncodedFeedText(article.Poster, maxNewsStringBytes, clientEncoding)
	article.Data = truncateEncodedFeedText(article.Data, maxNewsBodyBytes, clientEncoding)
	article.DataFlav = []byte(hotline.NewsFlavor)
	return article
}

func truncateEncodedFeedText(value string, maxBytes int, clientEncoding string) string {
	encoded := encodeFeedText(value, clientEncoding)
	if len(encoded) <= maxBytes {
		return encoded
	}
	if normalizedFeedEncodingName(clientEncoding) == "utf8" {
		return truncateUTF8(encoded, maxBytes)
	}
	return encoded[:maxBytes]
}

func encodeFeedText(value, clientEncoding string) string {
	if normalizedFeedEncodingName(clientEncoding) == "utf8" {
		return value
	}
	encoded, err := textencoding.ReplaceUnsupported(charmap.Macintosh.NewEncoder()).String(value)
	if err == nil {
		return encoded
	}
	return strings.Map(func(r rune) rune {
		if r <= 0x7f {
			return r
		}
		return '?'
	}, value)
}
