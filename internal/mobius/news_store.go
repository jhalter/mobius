package mobius

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/jhalter/hotline"
)

// The stored type of a news bundle and a news category: the protocol's item types as the two
// bytes ThreadedNews.yaml holds.
var (
	newsBundle   = [2]byte{0, byte(hotline.NewsBundle)}
	newsCategory = [2]byte{0, byte(hotline.NewsCategory)}
)

// ThreadedNewsMgr stores the server's threaded news: a tree of bundles and categories, with
// articles in the categories.
type ThreadedNewsMgr interface {
	ListArticles(newsPath []string) (hotline.NewsArticleList, error)
	GetArticle(newsPath []string, articleID uint32) *NewsArticle
	DeleteArticle(newsPath []string, articleID uint32, recursive bool) error
	PostArticle(newsPath []string, parentArticleID uint32, article NewsArticle) error
	CreateGrouping(newsPath []string, name string, t [2]byte) error
	GetCategories(paths []string) []NewsGrouping
	NewsItem(newsPath []string) NewsGrouping
	DeleteNewsItem(newsPath []string) error
}

// ThreadedNews contains the top level of threaded news categories, bundles, and articles. It is
// the document stored in ThreadedNews.yaml.
type ThreadedNews struct {
	Categories map[string]NewsGrouping `yaml:"Categories"`
}

// NewsGrouping is a stored news bundle or category. Bundles hold other groupings in SubCats;
// categories hold articles, keyed by article ID.
type NewsGrouping struct {
	Type     [2]byte                 `yaml:"Type,flow"` // newsBundle or newsCategory
	Name     string                  `yaml:"Name"`
	Articles map[uint32]*NewsArticle `yaml:"Articles"` // Optional, if Type is Category
	SubCats  map[string]NewsGrouping `yaml:"SubCats"`
	// LastArticleID is the highest number an article of the category has had. As on Hotline
	// Server 1.9.1 a number is never given twice, so it is kept when that article is deleted.
	LastArticleID uint32                 `yaml:"LastArticleID,omitempty"`
	FeedState     *NewsFeedCategoryState `yaml:"FeedState,omitempty"`
}

// NewsFeedCategoryState is durable import metadata for a feed-mapped category. It is only
// stored: the category list sent to clients is built by listEntry and never includes it.
type NewsFeedCategoryState struct {
	SourceURL    string            `yaml:"SourceURL"`
	ETag         string            `yaml:"ETag,omitempty"`
	LastModified string            `yaml:"LastModified,omitempty"`
	Imported     map[string]uint32 `yaml:"Imported"`
}

// NewsArticle is a stored news article. Its byte arrays keep the stored YAML format: each ID is
// four big-endian bytes, and Date is a hotline.NewsTime.
type NewsArticle struct {
	Title         string  `yaml:"Title"`
	Poster        string  `yaml:"Poster"`
	Date          [8]byte `yaml:"Date,flow"`
	PrevArt       [4]byte `yaml:"PrevArt,flow"`
	NextArt       [4]byte `yaml:"NextArt,flow"`
	ParentArt     [4]byte `yaml:"ParentArt,flow"`
	FirstChildArt [4]byte `yaml:"FirstChildArtArt,flow"`
	DataFlav      []byte  `yaml:"-"` // Not stored: see Flavor.
	Data          string  `yaml:"Data"`
	// Flavor is the MIME type the article was posted with, when it is not text/plain.
	Flavor string `yaml:"Flavor,omitempty"`
	// Flags are the flags the article was posted with. The server gives them back in the article
	// list and does nothing else with them.
	Flags uint32 `yaml:"Flags,omitempty"`
}

// threadedNewsYAML, newsGroupingYAML and newsArticleYAML are the layout of ThreadedNews.yaml:
// ThreadedNews, NewsGrouping and NewsArticle with the text that clients supply as yamlText.
type threadedNewsYAML struct {
	Categories map[yamlText]NewsGrouping `yaml:"Categories"`
}

type newsGroupingYAML struct {
	Type          [2]byte                   `yaml:"Type,flow"`
	Name          yamlText                  `yaml:"Name"`
	Articles      map[uint32]*NewsArticle   `yaml:"Articles"`
	SubCats       map[yamlText]NewsGrouping `yaml:"SubCats"`
	LastArticleID uint32                    `yaml:"LastArticleID,omitempty"`
	FeedState     *NewsFeedCategoryState    `yaml:"FeedState,omitempty"`
}

type newsArticleYAML struct {
	Title         yamlText `yaml:"Title"`
	Poster        yamlText `yaml:"Poster"`
	Date          [8]byte  `yaml:"Date,flow"`
	PrevArt       [4]byte  `yaml:"PrevArt,flow"`
	NextArt       [4]byte  `yaml:"NextArt,flow"`
	ParentArt     [4]byte  `yaml:"ParentArt,flow"`
	FirstChildArt [4]byte  `yaml:"FirstChildArtArt,flow"`
	Data          yamlText `yaml:"Data"`
	Flavor        yamlText `yaml:"Flavor,omitempty"`
	Flags         uint32   `yaml:"Flags,omitempty"`
}

// MarshalYAML writes the news in the layout of ThreadedNews.yaml.
func (n ThreadedNews) MarshalYAML() (any, error) {
	return threadedNewsYAML{Categories: yamlTextKeys(n.Categories)}, nil
}

// MarshalYAML writes the bundle or category in the layout of ThreadedNews.yaml.
func (g NewsGrouping) MarshalYAML() (any, error) {
	return newsGroupingYAML{
		Type:          g.Type,
		Name:          yamlText(g.Name),
		Articles:      g.Articles,
		SubCats:       yamlTextKeys(g.SubCats),
		LastArticleID: g.LastArticleID,
		FeedState:     g.FeedState,
	}, nil
}

// MarshalYAML writes the article in the layout of ThreadedNews.yaml.
func (a NewsArticle) MarshalYAML() (any, error) {
	return newsArticleYAML{
		Title:         yamlText(a.Title),
		Poster:        yamlText(a.Poster),
		Date:          a.Date,
		PrevArt:       a.PrevArt,
		NextArt:       a.NextArt,
		ParentArt:     a.ParentArt,
		FirstChildArt: a.FirstChildArt,
		Data:          yamlText(a.Data),
		Flavor:        yamlText(a.Flavor),
		Flags:         a.Flags,
	}, nil
}

// maxNewsFlavorBytes is the most Hotline Server 1.9.1 keeps of an article's flavor.
const maxNewsFlavorBytes = 31

// flavor returns the MIME type of the article.
func (a *NewsArticle) flavor() string {
	if a.Flavor == "" {
		return hotline.NewsFlavor
	}
	return a.Flavor
}

// nextArticleID returns the number of the category's next article and counts it as given.
func (g *NewsGrouping) nextArticleID() (uint32, error) {
	last := g.LastArticleID
	for id := range g.Articles {
		last = max(last, id)
	}
	if last == math.MaxUint32 {
		return 0, errors.New("news category exhausted article IDs")
	}
	g.LastArticleID = last + 1
	return g.LastArticleID, nil
}

// listEntry returns the grouping's entry in a TranGetNewsCatNameList reply.
func (g NewsGrouping) listEntry() hotline.NewsItem {
	return hotline.NewsItem{
		Type:  hotline.NewsItemType(binary.BigEndian.Uint16(g.Type[:])),
		Count: uint16(len(g.Articles) + len(g.SubCats)),
		Name:  g.Name,
	}
}

// articleList returns the list of the category's articles for a TranGetNewsArtNameList reply.
// As on Hotline Server 1.9.1 it goes thread by thread: each article is followed by its replies,
// and each of those by its own, before the next article of the same level.
func (g NewsGrouping) articleList() (hotline.NewsArticleList, error) {
	newsArts := make([]hotline.NewsArticleInfo, 0, len(g.Articles))
	replies := threads(g.Articles)
	var list func(parentID uint32)
	list = func(parentID uint32) {
		for _, id := range replies[parentID] {
			art := g.Articles[id]
			newsArts = append(newsArts, hotline.NewsArticleInfo{
				ID:          id, // The map key is the article's ID.
				TimeStamp:   art.Date,
				ParentID:    parentID,
				Flags:       art.Flags,
				Title:       art.Title,
				Poster:      art.Poster,
				ArticleSize: uint16(min(len(art.Data), math.MaxUint16)),
			})
			list(id)
		}
	}
	list(0)

	return hotline.NewsArticleList{Articles: newsArts}, nil
}

// encodeArticleList encodes list for field 321, each article with the flavor it was posted
// with, which flavor gives for an article's ID.
func encodeArticleList(list hotline.NewsArticleList, flavor func(id uint32) string) ([]byte, error) {
	head := list
	head.Articles = nil
	b, err := head.MarshalBinary()
	if err != nil {
		return nil, err
	}
	binary.BigEndian.PutUint32(b[4:8], uint32(len(list.Articles)))

	// An entry ends with its one flavor: the length of its name, the name, and the size of the text.
	const plainTail = 1 + len(hotline.NewsFlavor) + 2
	for i, art := range list.Articles {
		entry, err := art.MarshalBinary()
		if err != nil {
			return nil, fmt.Errorf("news article %d: %w", i+1, err)
		}
		if f := flavor(art.ID); f != hotline.NewsFlavor && len(f) <= math.MaxUint8 {
			entry = append(entry[:len(entry)-plainTail], byte(len(f)))
			entry = append(entry, f...)
			entry = binary.BigEndian.AppendUint16(entry, art.ArticleSize)
		}
		b = append(b, entry...)
	}
	return b, nil
}
