package mobius

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/jhalter/hotline"
)

var errNewsArticleListTooLarge = errors.New("hotline news article list exceeds 65,535 bytes")

type feedImportResult struct {
	count        int
	limitReached bool
}

func (n *ThreadedNewsYAML) validateFeedCategory(newsPath []string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, _, category, ok := n.feedCategoryLocked(newsPath)
	if !ok {
		return errors.New("target category does not exist")
	}
	if category.Type != newsCategory {
		return errors.New("target must be an ordinary news category")
	}
	return nil
}

// storedPathLocked returns newsPath with each name as the news tree has it, whatever its case in
// newsPath. A path that leads to nothing is returned as it is.
func (n *ThreadedNewsYAML) storedPathLocked(newsPath []string) []string {
	stored := make([]string, 0, len(newsPath))
	items := n.ThreadedNews.Categories
	for _, name := range newsPath {
		key, ok := newsKey(items, name)
		if !ok {
			return newsPath
		}
		stored = append(stored, key)
		items = items[key].SubCats
	}
	return stored
}

func (n *ThreadedNewsYAML) feedValidators(newsPath []string, sourceURL string) (feedHTTPValidators, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, _, category, ok := n.feedCategoryLocked(newsPath)
	if !ok {
		return feedHTTPValidators{}, errors.New("feed target category no longer exists")
	}
	if category.Type != newsCategory {
		return feedHTTPValidators{}, errors.New("feed target is no longer an ordinary news category")
	}
	if category.FeedState == nil || category.FeedState.SourceURL != sourceURL {
		return feedHTTPValidators{}, nil
	}
	return feedHTTPValidators{
		etag:         category.FeedState.ETag,
		lastModified: category.FeedState.LastModified,
	}, nil
}

func (m *FeedNewsManager) importFeedArticles(
	feed *configuredNewsFeed,
	etag string,
	lastModified string,
	items []normalizedFeedItem,
) (feedImportResult, error) {
	n := m.base
	n.mu.Lock()
	defer n.mu.Unlock()

	// A reload may have replaced or removed this mapping during the HTTP request.
	if m.feeds[newsPathKey(feed.wirePath)] != feed {
		return feedImportResult{}, nil
	}
	sourceURL := feed.config.URL
	parent, name, original, ok := n.feedCategoryLocked(feed.wirePath)
	if !ok {
		return feedImportResult{}, errors.New("feed target category no longer exists")
	}
	if original.Type != newsCategory {
		return feedImportResult{}, errors.New("feed target is no longer an ordinary news category")
	}

	working := cloneNewsCategory(original)
	if working.Articles == nil {
		working.Articles = make(map[uint32]*NewsArticle)
	}
	if working.FeedState == nil {
		working.FeedState = &NewsFeedCategoryState{Imported: make(map[string]uint32)}
	}
	if working.FeedState.Imported == nil {
		working.FeedState.Imported = make(map[string]uint32)
	}

	result := feedImportResult{}
	for _, item := range items {
		identityHash := feedIdentityHash(sourceURL, item.identity)
		if _, seen := working.FeedState.Imported[identityHash]; seen {
			continue
		}

		articleID, err := working.nextArticleID()
		if err != nil {
			return feedImportResult{}, err
		}
		article := item.article
		article.PrevArt = [4]byte{}
		article.NextArt = [4]byte{}
		article.ParentArt = [4]byte{}
		article.FirstChildArt = [4]byte{}
		article.DataFlav = []byte(hotline.NewsFlavor)
		working.Articles[articleID] = &article

		if err := validateNewsArticleListSize(working.Articles); err != nil {
			delete(working.Articles, articleID)
			if errors.Is(err, errNewsArticleListTooLarge) {
				result.limitReached = true
				break
			}
			return feedImportResult{}, err
		}

		working.FeedState.Imported[identityHash] = articleID
		result.count++
	}

	if !result.limitReached {
		working.FeedState.SourceURL = sourceURL
		working.FeedState.ETag = etag
		working.FeedState.LastModified = lastModified
	}

	if result.count > 0 {
		linkArticles(working.Articles)
	}

	if result.count == 0 && feedStateEqual(original.FeedState, working.FeedState) {
		return result, nil
	}
	parent[name] = working
	if err := n.writeFile(); err != nil {
		parent[name] = original
		return feedImportResult{}, fmt.Errorf("persist imported feed articles: %w", err)
	}
	return result, nil
}

func (n *ThreadedNewsYAML) feedCategoryLocked(newsPath []string) (map[string]NewsGrouping, string, NewsGrouping, bool) {
	if len(newsPath) == 0 {
		return nil, "", NewsGrouping{}, false
	}
	categories := n.ThreadedNews.Categories
	for i, segment := range newsPath {
		// The case of a name does not matter: the item is returned under the name it has.
		segment, ok := newsKey(categories, segment)
		if !ok {
			return nil, "", NewsGrouping{}, false
		}
		category := categories[segment]
		if i == len(newsPath)-1 {
			return categories, segment, category, true
		}
		categories = category.SubCats
		if categories == nil {
			return nil, "", NewsGrouping{}, false
		}
	}
	return nil, "", NewsGrouping{}, false
}

func cloneNewsCategory(category NewsGrouping) NewsGrouping {
	clone := category
	clone.Articles = make(map[uint32]*NewsArticle, len(category.Articles))
	for id, article := range category.Articles {
		if article == nil {
			clone.Articles[id] = nil
			continue
		}
		articleClone := *article
		articleClone.DataFlav = slices.Clone(article.DataFlav)
		clone.Articles[id] = &articleClone
	}
	clone.SubCats = make(map[string]NewsGrouping, len(category.SubCats))
	for name, subcategory := range category.SubCats {
		clone.SubCats[name] = cloneNewsCategory(subcategory)
	}
	if category.FeedState != nil {
		state := *category.FeedState
		state.Imported = make(map[string]uint32, len(category.FeedState.Imported))
		for identity, id := range category.FeedState.Imported {
			state.Imported[identity] = id
		}
		clone.FeedState = &state
	}
	return clone
}

func validateNewsArticleListSize(articles map[uint32]*NewsArticle) error {
	category := NewsGrouping{Articles: articles}
	list, err := category.articleList()
	if err != nil {
		return err
	}
	encoded, err := encodeArticleList(list, func(id uint32) string { return articles[id].flavor() })
	if err != nil {
		return err
	}
	if len(encoded) > math.MaxUint16 {
		return errNewsArticleListTooLarge
	}
	return nil
}

func feedIdentityHash(sourceURL, identity string) string {
	hash := sha256.Sum256([]byte(sourceURL + "\x00" + identity))
	return hex.EncodeToString(hash[:])
}

func feedStateEqual(a, b *NewsFeedCategoryState) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.SourceURL != b.SourceURL || a.ETag != b.ETag || a.LastModified != b.LastModified || len(a.Imported) != len(b.Imported) {
		return false
	}
	for identity, id := range a.Imported {
		if b.Imported[identity] != id {
			return false
		}
	}
	return true
}
