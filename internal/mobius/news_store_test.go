package mobius

import (
	"testing"

	"github.com/jhalter/go-hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewsGrouping_ArticleList(t *testing.T) {
	t.Run("empty category", func(t *testing.T) {
		got, err := NewsGrouping{Type: newsCategory, Articles: map[uint32]*NewsArticle{}}.articleList()
		require.NoError(t, err)
		assert.Equal(t, 0, got.Count)
		assert.Empty(t, got.NewsArtList)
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
		assert.Equal(t, 2, got.Count)

		var want []byte
		for _, a := range []hotline.NewsArtList{
			{ID: [4]byte{0, 0, 0, 1}, TimeStamp: g.Articles[1].Date, Title: []byte("First"), Poster: []byte("A"), ArticleSize: [2]byte{0, 4}},
			{ID: [4]byte{0, 0, 0, 2}, TimeStamp: g.Articles[2].Date, ParentID: [4]byte{0, 0, 0, 1}, Title: []byte("Second"), Poster: []byte("B"), ArticleSize: [2]byte{0, 3}},
		} {
			b, err := a.MarshalBinary()
			require.NoError(t, err)
			want = append(want, b...)
		}
		assert.Equal(t, want, got.NewsArtList)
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

func TestNewsArticle_ConvertsToNewsArtData(t *testing.T) {
	art := NewsArticle{Title: "T", Poster: "P", Data: "body", FirstChildArt: [4]byte{0, 0, 0, 9}}
	got := hotline.NewsArtData(art)
	assert.Equal(t, "T", got.Title)
	assert.Equal(t, [4]byte{0, 0, 0, 9}, got.FirstChildArt)
	assert.Equal(t, [2]byte{0, 4}, got.DataSize())
}
