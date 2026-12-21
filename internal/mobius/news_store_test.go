package mobius

import (
	"math"
	"strings"
	"testing"

	"github.com/jhalter/go-hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewsGrouping_ArticleList(t *testing.T) {
	t.Run("empty category", func(t *testing.T) {
		got, err := NewsGrouping{Type: newsCategory, Articles: map[uint32]*NewsArticle{}}.articleList()
		require.NoError(t, err)
		assert.Equal(t, hotline.NewsArtListData{Articles: []hotline.NewsArtList{}}, got)
	})

	t.Run("articles are listed in ID order", func(t *testing.T) {
		g := NewsGrouping{
			Type: newsCategory,
			Articles: map[uint32]*NewsArticle{
				2: {Title: "Second", Poster: "B", Date: [8]byte{0, 1, 2, 3, 4, 5, 6, 8}, ParentArt: [4]byte{0, 0, 0, 1}, Data: "two"},
				1: {Title: "First", Poster: "A", Date: [8]byte{0, 1, 2, 3, 4, 5, 6, 7}, Data: "one!"},
			},
		}
		got, err := g.articleList()
		require.NoError(t, err)
		assert.Equal(t, []hotline.NewsArtList{
			{ID: 1, TimeStamp: g.Articles[1].Date, Title: "First", Poster: "A", ArticleSize: 4},
			{ID: 2, TimeStamp: g.Articles[2].Date, ParentID: 1, Title: "Second", Poster: "B", ArticleSize: 3},
		}, got.Articles)
	})
}

func TestNewsGrouping_ListEntry(t *testing.T) {
	g := NewsGrouping{
		Type:      newsCategory,
		Name:      "General",
		Articles:  map[uint32]*NewsArticle{1: {}, 2: {}},
		FeedState: &NewsFeedCategoryState{SourceURL: "https://example.com/feed"},
	}
	assert.Equal(t, hotline.NewsCategoryListData15{Type: hotline.NewsCategory, Count: 2, Name: "General"}, g.listEntry())

	b := NewsGrouping{Type: newsBundle, Name: "Bundle", SubCats: map[string]NewsGrouping{"a": {}}}
	assert.Equal(t, hotline.NewsCategoryListData15{Type: hotline.NewsBundle, Count: 1, Name: "Bundle"}, b.listEntry())
}

// An article's listed size is its length in bytes, held at the most a 2-byte size can say.
func TestNewsGrouping_ArticleList_size(t *testing.T) {
	g := NewsGrouping{Type: newsCategory, Articles: map[uint32]*NewsArticle{
		1: {Data: "héllo"},
		2: {Data: strings.Repeat("x", 70000)},
	}}
	got, err := g.articleList()
	require.NoError(t, err)
	require.Len(t, got.Articles, 2)
	assert.Equal(t, uint16(6), got.Articles[0].ArticleSize)
	assert.Equal(t, uint16(math.MaxUint16), got.Articles[1].ArticleSize)
}
