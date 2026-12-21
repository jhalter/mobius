package mobius

import (
	"cmp"
	"encoding/binary"
	"slices"

	"github.com/jhalter/go-hotline"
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
	ListArticles(newsPath []string) (hotline.NewsArtListData, error)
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
	Type      [2]byte                 `yaml:"Type,flow"` // newsBundle or newsCategory
	Name      string                  `yaml:"Name"`
	Articles  map[uint32]*NewsArticle `yaml:"Articles"` // Optional, if Type is Category
	SubCats   map[string]NewsGrouping `yaml:"SubCats"`
	FeedState *NewsFeedCategoryState  `yaml:"FeedState,omitempty"`
}

// NewsFeedCategoryState is durable import metadata for a feed-mapped category. It is only
// stored: the category list sent to clients is built by listEntry and never includes it.
type NewsFeedCategoryState struct {
	SourceURL    string            `yaml:"SourceURL"`
	ETag         string            `yaml:"ETag,omitempty"`
	LastModified string            `yaml:"LastModified,omitempty"`
	Imported     map[string]uint32 `yaml:"Imported"`
}

// NewsArticle is a stored news article. Its fields match hotline.NewsArtData, so one converts
// to the other.
type NewsArticle struct {
	Title         string  `yaml:"Title"`
	Poster        string  `yaml:"Poster"`
	Date          [8]byte `yaml:"Date,flow"`
	PrevArt       [4]byte `yaml:"PrevArt,flow"`
	NextArt       [4]byte `yaml:"NextArt,flow"`
	ParentArt     [4]byte `yaml:"ParentArt,flow"`
	FirstChildArt [4]byte `yaml:"FirstChildArtArt,flow"`
	DataFlav      []byte  `yaml:"-"` // MIME type string. Always "text/plain".
	Data          string  `yaml:"Data"`
}

// listEntry returns the grouping's entry in a TranGetNewsCatNameList reply.
func (g NewsGrouping) listEntry() hotline.NewsCategoryListData15 {
	return hotline.NewsCategoryListData15{
		Type:  hotline.NewsItemType(binary.BigEndian.Uint16(g.Type[:])),
		Count: uint16(len(g.Articles) + len(g.SubCats)),
		Name:  g.Name,
	}
}

// articleList returns the list of the category's articles, sorted by ID, for a
// TranGetNewsArtNameList reply.
func (g NewsGrouping) articleList() (hotline.NewsArtListData, error) {
	newsArts := make([]hotline.NewsArtList, 0, len(g.Articles))
	for id, art := range g.Articles {
		newsArts = append(newsArts, hotline.NewsArtList{
			ID:          [4]byte(binary.BigEndian.AppendUint32(nil, id)), // The map key is the article's ID.
			TimeStamp:   art.Date,
			ParentID:    art.ParentArt,
			Title:       []byte(art.Title),
			Poster:      []byte(art.Poster),
			ArticleSize: (*hotline.NewsArtData)(art).DataSize(),
		})
	}

	// Sorting by ID is what lets clients display the threading correctly.
	slices.SortFunc(newsArts, func(a, b hotline.NewsArtList) int {
		return cmp.Compare(binary.BigEndian.Uint32(a.ID[:]), binary.BigEndian.Uint32(b.ID[:]))
	})

	var payload []byte
	for _, v := range newsArts {
		b, err := v.MarshalBinary()
		if err != nil {
			return hotline.NewsArtListData{}, err
		}
		payload = append(payload, b...)
	}

	return hotline.NewsArtListData{
		Count:       len(newsArts),
		Name:        []byte{},
		Description: []byte{},
		NewsArtList: payload,
	}, nil
}
