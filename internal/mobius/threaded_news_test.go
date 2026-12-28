package mobius

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// newTestThreadedNews creates a ThreadedNewsYAML backed by a YAML fixture file
// in a temporary directory. The fixture contains:
//   - "General" (NewsCategory) with one article (ID 1)
//   - "Archive" (NewsBundle) with subcategory "Old News" containing one article (ID 1)
func newTestThreadedNews(t *testing.T) *ThreadedNewsYAML {
	t.Helper()

	tn := ThreadedNews{
		Categories: map[string]NewsGrouping{
			"General": {
				Name: "General",
				Type: newsCategory,
				Articles: map[uint32]*NewsArticle{
					1: {
						Title:  "Welcome",
						Poster: "admin",
						Data:   "Hello world",
					},
				},
				SubCats: make(map[string]NewsGrouping),
			},
			"Archive": {
				Name: "Archive",
				Type: newsBundle,
				SubCats: map[string]NewsGrouping{
					"Old News": {
						Name: "Old News",
						Type: newsCategory,
						Articles: map[uint32]*NewsArticle{
							1: {
								Title:  "Legacy Post",
								Poster: "olduser",
								Data:   "Old content",
							},
						},
						SubCats: make(map[string]NewsGrouping),
					},
				},
			},
		},
	}

	dir := t.TempDir()
	fp := filepath.Join(dir, "ThreadedNews.yaml")

	data, err := yaml.Marshal(&tn)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(fp, data, 0644))

	result, err := NewThreadedNewsYAML(fp)
	require.NoError(t, err)

	return result
}

func TestThreadedNewsYAML_GetCategories(t *testing.T) {
	tn := newTestThreadedNews(t)

	t.Run("returns top-level categories sorted by name", func(t *testing.T) {
		cats := tn.GetCategories(nil)
		require.Len(t, cats, 2)
		assert.Equal(t, "Archive", cats[0].Name)
		assert.Equal(t, "General", cats[1].Name)
	})

	t.Run("returns subcategories for a bundle", func(t *testing.T) {
		cats := tn.GetCategories([]string{"Archive"})
		require.Len(t, cats, 1)
		assert.Equal(t, "Old News", cats[0].Name)
	})

	t.Run("returns empty slice for path with no children", func(t *testing.T) {
		cats := tn.GetCategories([]string{"Archive", "Old News"})
		assert.Empty(t, cats)
	})
}

func TestThreadedNewsYAML_NewsItem(t *testing.T) {
	tn := newTestThreadedNews(t)

	t.Run("retrieves top-level item", func(t *testing.T) {
		item := tn.NewsItem([]string{"General"})
		assert.Equal(t, "General", item.Name)
		assert.Equal(t, newsCategory, item.Type)
	})

	t.Run("retrieves nested item", func(t *testing.T) {
		item := tn.NewsItem([]string{"Archive", "Old News"})
		assert.Equal(t, "Old News", item.Name)
		assert.Equal(t, newsCategory, item.Type)
	})
}

func TestThreadedNewsYAML_GetArticle(t *testing.T) {
	tn := newTestThreadedNews(t)

	t.Run("returns existing article", func(t *testing.T) {
		art := tn.GetArticle([]string{"General"}, 1)
		require.NotNil(t, art)
		assert.Equal(t, "Welcome", art.Title)
		assert.Equal(t, "admin", art.Poster)
		assert.Equal(t, "Hello world", art.Data)
	})

	t.Run("returns nil for missing article ID", func(t *testing.T) {
		art := tn.GetArticle([]string{"General"}, 999)
		assert.Nil(t, art)
	})

	t.Run("returns article in nested category", func(t *testing.T) {
		art := tn.GetArticle([]string{"Archive", "Old News"}, 1)
		require.NotNil(t, art)
		assert.Equal(t, "Legacy Post", art.Title)
	})
}

func TestThreadedNewsYAML_ListArticles(t *testing.T) {
	tn := newTestThreadedNews(t)

	t.Run("lists articles for a category with articles", func(t *testing.T) {
		artList, err := tn.ListArticles([]string{"General"})
		require.NoError(t, err)
		assert.Equal(t, 1, len(artList.Articles))
		assert.NotEmpty(t, artList.Articles[0].Title)
	})

	t.Run("lists articles for nested category", func(t *testing.T) {
		artList, err := tn.ListArticles([]string{"Archive", "Old News"})
		require.NoError(t, err)
		assert.Equal(t, 1, len(artList.Articles))
	})
}

func TestThreadedNewsYAML_PostArticle(t *testing.T) {
	t.Run("posts article to empty category and persists", func(t *testing.T) {
		tn := newTestThreadedNews(t)

		// Create a new empty category first.
		err := tn.CreateGrouping(nil, "Fresh", newsCategory)
		require.NoError(t, err)

		article := NewsArticle{
			Title:  "First Post",
			Poster: "user1",
			Data:   "Content here",
		}
		err = tn.PostArticle([]string{"Fresh"}, 0, article)
		require.NoError(t, err)

		// Verify article was stored with ID 1.
		art := tn.GetArticle([]string{"Fresh"}, 1)
		require.NotNil(t, art)
		assert.Equal(t, "First Post", art.Title)
		assert.Equal(t, "Content here", art.Data)

		// Verify persistence by reloading.
		require.NoError(t, tn.Reload())
		art = tn.GetArticle([]string{"Fresh"}, 1)
		require.NotNil(t, art)
		assert.Equal(t, "First Post", art.Title)
	})

	t.Run("posts second article and links to previous", func(t *testing.T) {
		tn := newTestThreadedNews(t)

		// General already has article 1. Post a second one.
		article := NewsArticle{
			Title:  "Second Post",
			Poster: "user2",
			Data:   "More content",
		}
		err := tn.PostArticle([]string{"General"}, 0, article)
		require.NoError(t, err)

		// New article should be ID 2.
		art := tn.GetArticle([]string{"General"}, 2)
		require.NotNil(t, art)
		assert.Equal(t, "Second Post", art.Title)

		// PrevArt of the new article should point to article 1.
		prevID := binary.BigEndian.Uint32(art.PrevArt[:])
		assert.Equal(t, uint32(1), prevID)

		// NextArt of the first article should point to article 2.
		first := tn.GetArticle([]string{"General"}, 1)
		require.NotNil(t, first)
		nextID := binary.BigEndian.Uint32(first.NextArt[:])
		assert.Equal(t, uint32(2), nextID)
	})

	t.Run("reply sets parent FirstChildArt", func(t *testing.T) {
		tn := newTestThreadedNews(t)

		// Post a reply to article 1 in General.
		reply := NewsArticle{
			Title:  "Reply",
			Poster: "replier",
			Data:   "I agree",
		}
		err := tn.PostArticle([]string{"General"}, 1, reply)
		require.NoError(t, err)

		// The reply should be article 2.
		replyArt := tn.GetArticle([]string{"General"}, 2)
		require.NotNil(t, replyArt)

		// ParentArt should be set to 1.
		parentID := binary.BigEndian.Uint32(replyArt.ParentArt[:])
		assert.Equal(t, uint32(1), parentID)

		// Parent article's FirstChildArt should now point to 2.
		parent := tn.GetArticle([]string{"General"}, 1)
		require.NotNil(t, parent)
		firstChild := binary.BigEndian.Uint32(parent.FirstChildArt[:])
		assert.Equal(t, uint32(2), firstChild)
	})

	t.Run("returns error for empty news path", func(t *testing.T) {
		tn := newTestThreadedNews(t)
		err := tn.PostArticle(nil, 0, NewsArticle{})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid news path")
	})
}

func TestThreadedNewsYAML_DeleteArticle(t *testing.T) {
	tn := newTestThreadedNews(t)

	// Confirm article exists before deletion.
	art := tn.GetArticle([]string{"General"}, 1)
	require.NotNil(t, art)

	err := tn.DeleteArticle([]string{"General"}, 1, false)
	require.NoError(t, err)

	// Article should be gone.
	art = tn.GetArticle([]string{"General"}, 1)
	assert.Nil(t, art)

	// Verify persistence.
	require.NoError(t, tn.Reload())
	art = tn.GetArticle([]string{"General"}, 1)
	assert.Nil(t, art)
}

func TestThreadedNewsYAML_DeleteArticle_EmptyPath(t *testing.T) {
	tn := newTestThreadedNews(t)
	err := tn.DeleteArticle(nil, 1, false)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid news path")
}

func TestThreadedNewsYAML_CreateGrouping(t *testing.T) {
	t.Run("creates a new top-level bundle", func(t *testing.T) {
		tn := newTestThreadedNews(t)

		err := tn.CreateGrouping(nil, "NewBundle", newsBundle)
		require.NoError(t, err)

		cats := tn.GetCategories(nil)
		var names []string
		for _, c := range cats {
			names = append(names, c.Name)
		}
		assert.Contains(t, names, "NewBundle")

		// Verify the type.
		item := tn.NewsItem([]string{"NewBundle"})
		assert.Equal(t, newsBundle, item.Type)

		// Verify persistence.
		require.NoError(t, tn.Reload())
		item = tn.NewsItem([]string{"NewBundle"})
		assert.Equal(t, "NewBundle", item.Name)
	})

	t.Run("creates a nested category inside a bundle", func(t *testing.T) {
		tn := newTestThreadedNews(t)

		err := tn.CreateGrouping([]string{"Archive"}, "Recent", newsCategory)
		require.NoError(t, err)

		cats := tn.GetCategories([]string{"Archive"})
		var names []string
		for _, c := range cats {
			names = append(names, c.Name)
		}
		assert.Contains(t, names, "Recent")
		assert.Contains(t, names, "Old News")

		item := tn.NewsItem([]string{"Archive", "Recent"})
		assert.Equal(t, newsCategory, item.Type)
	})
}

func TestThreadedNewsYAML_CreateGroupingRejectsDuplicates(t *testing.T) {
	for _, existingPath := range [][]string{{"General"}, {"Archive"}, {"Archive", "Old News"}} {
		for typeName, newType := range map[string][2]byte{"category": newsCategory, "bundle": newsBundle} {
			t.Run(filepath.Join(existingPath...)+"/"+typeName, func(t *testing.T) {
				tn := newTestThreadedNews(t)
				beforeDisk, err := os.ReadFile(tn.filePath)
				require.NoError(t, err)
				beforeMemory, err := yaml.Marshal(tn.ThreadedNews)
				require.NoError(t, err)

				err = tn.CreateGrouping(existingPath[:len(existingPath)-1], existingPath[len(existingPath)-1], newType)

				require.ErrorContains(t, err, "already exists")
				afterMemory, err := yaml.Marshal(tn.ThreadedNews)
				require.NoError(t, err)
				assert.Equal(t, beforeMemory, afterMemory, "articles and subcategories must remain in memory")
				afterDisk, err := os.ReadFile(tn.filePath)
				require.NoError(t, err)
				assert.Equal(t, beforeDisk, afterDisk, "duplicate creation must not change the saved news")
				require.NoError(t, tn.Reload())
				afterReload, err := yaml.Marshal(tn.ThreadedNews)
				require.NoError(t, err)
				assert.Equal(t, beforeMemory, afterReload)
			})
		}
	}
}

func TestThreadedNewsYAML_DeleteNewsItem(t *testing.T) {
	t.Run("deletes a top-level category", func(t *testing.T) {
		tn := newTestThreadedNews(t)

		err := tn.DeleteNewsItem([]string{"General"})
		require.NoError(t, err)

		cats := tn.GetCategories(nil)
		for _, c := range cats {
			assert.NotEqual(t, "General", c.Name)
		}

		// Verify persistence.
		require.NoError(t, tn.Reload())
		cats = tn.GetCategories(nil)
		for _, c := range cats {
			assert.NotEqual(t, "General", c.Name)
		}
	})

	t.Run("deletes a nested subcategory", func(t *testing.T) {
		tn := newTestThreadedNews(t)

		err := tn.DeleteNewsItem([]string{"Archive", "Old News"})
		require.NoError(t, err)

		cats := tn.GetCategories([]string{"Archive"})
		assert.Empty(t, cats)
	})
}

func TestThreadedNewsYAML_Load(t *testing.T) {
	t.Run("loads from valid fixture file", func(t *testing.T) {
		tn := newTestThreadedNews(t)

		// Verify data loaded correctly.
		assert.NotNil(t, tn.ThreadedNews.Categories)
		assert.Contains(t, tn.ThreadedNews.Categories, "General")
		assert.Contains(t, tn.ThreadedNews.Categories, "Archive")
	})

	t.Run("returns error for missing file", func(t *testing.T) {
		_, err := NewThreadedNewsYAML("/nonexistent/path/ThreadedNews.yaml")
		assert.Error(t, err)
	})

	t.Run("returns error for invalid YAML", func(t *testing.T) {
		dir := t.TempDir()
		fp := filepath.Join(dir, "bad.yaml")
		require.NoError(t, os.WriteFile(fp, []byte(":::not yaml[[["), 0644))

		_, err := NewThreadedNewsYAML(fp)
		assert.Error(t, err)
	})
}

// readNewsFile returns the YAML file backing tn, so tests can show a refused request wrote nothing.
func readNewsFile(t *testing.T, tn *ThreadedNewsYAML) []byte {
	t.Helper()
	data, err := os.ReadFile(tn.filePath)
	require.NoError(t, err)
	return data
}

func TestThreadedNewsYAML_PostArticleRefusesNonCategories(t *testing.T) {
	tests := []struct {
		name string
		path []string
	}{
		{name: "missing top-level category", path: []string{"Missing"}},
		{name: "missing category in a bundle", path: []string{"Archive", "Missing"}},
		{name: "missing bundle", path: []string{"Missing", "Deeper"}},
		{name: "path through a category", path: []string{"General", "Missing"}},
		{name: "bundle", path: []string{"Archive"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tn := newTestThreadedNews(t)
			before := readNewsFile(t, tn)

			err := tn.PostArticle(tt.path, 0, NewsArticle{Title: "junk", Poster: "guest"})
			require.ErrorIs(t, err, errNotNewsCategory)

			assert.Equal(t, before, readNewsFile(t, tn), "a refused post must not rewrite the news file")
			require.NoError(t, tn.Reload())
			assert.Len(t, tn.GetCategories(nil), 2)
			assert.Len(t, tn.GetCategories([]string{"Archive"}), 1)
			assert.Empty(t, tn.GetCategories([]string{"General"}))
			assert.Empty(t, tn.NewsItem([]string{"Archive"}).Articles)
		})
	}
}

// As on Hotline Server 1.9.1, a reply to an article that is not there starts a thread.
func TestThreadedNewsYAML_ReplyToMissingParentStartsAThread(t *testing.T) {
	tn := newTestThreadedNews(t)

	require.NoError(t, tn.PostArticle([]string{"General"}, 99, NewsArticle{Title: "Reply", Poster: "guest"}))

	posted := tn.GetArticle([]string{"General"}, 2)
	require.NotNil(t, posted)
	assert.Equal(t, [4]byte{}, posted.ParentArt)
	assert.Equal(t, [4]byte{0, 0, 0, 1}, posted.PrevArt)
	assert.Equal(t, [4]byte{0, 0, 0, 2}, tn.GetArticle([]string{"General"}, 1).NextArt)
}

func TestThreadedNewsYAML_PostArticleRefusesLongTitleOrPoster(t *testing.T) {
	long := strings.Repeat("x", maxNewsStringBytes+1)
	for _, article := range []NewsArticle{
		{Title: long, Poster: "guest"},
		{Title: "title", Poster: long},
	} {
		tn := newTestThreadedNews(t)
		before := readNewsFile(t, tn)

		err := tn.PostArticle([]string{"General"}, 0, article)
		require.ErrorIs(t, err, errNewsArticleFieldTooLong)
		assert.Equal(t, before, readNewsFile(t, tn))
		assert.Nil(t, tn.GetArticle([]string{"General"}, 2))
	}

	t.Run("255 bytes is allowed", func(t *testing.T) {
		tn := newTestThreadedNews(t)
		limit := strings.Repeat("x", maxNewsStringBytes)
		require.NoError(t, tn.PostArticle([]string{"General"}, 0, NewsArticle{Title: limit, Poster: limit}))

		list, err := tn.ListArticles([]string{"General"})
		require.NoError(t, err)
		assert.Equal(t, 2, len(list.Articles))
	})
}

func TestThreadedNewsYAML_PostArticleRefusesListOverLimit(t *testing.T) {
	tn := newTestThreadedNews(t)
	long := strings.Repeat("x", maxNewsStringBytes)

	// Each listed article takes about 550 bytes, so the 64 KiB list fills after roughly 120 posts.
	var err error
	posted := 0
	for ; posted < 200; posted++ {
		err = tn.PostArticle([]string{"General"}, 0, NewsArticle{Title: long, Poster: long})
		if err != nil {
			break
		}
	}
	require.ErrorIs(t, err, errNewsArticleListTooLarge)
	require.Greater(t, posted, 100)

	before := readNewsFile(t, tn)
	require.ErrorIs(t, tn.PostArticle([]string{"General"}, 0, NewsArticle{Title: long, Poster: long}), errNewsArticleListTooLarge)
	assert.Equal(t, before, readNewsFile(t, tn), "a refused post must not rewrite the news file")

	list, err := tn.ListArticles([]string{"General"})
	require.NoError(t, err)
	assert.Equal(t, posted+1, len(list.Articles))
	encoded, err := list.MarshalBinary()
	require.NoError(t, err)
	assert.LessOrEqual(t, len(encoded), math.MaxUint16)

	// The last stored article must not link to the refused one.
	last := tn.GetArticle([]string{"General"}, uint32(posted+1))
	require.NotNil(t, last)
	assert.Equal(t, [4]byte{}, last.NextArt)

	// A short post still fits in the remaining space.
	require.NoError(t, tn.PostArticle([]string{"General"}, 0, NewsArticle{Title: "t", Poster: "p"}))
}

func TestThreadedNewsYAML_DeleteArticleRefusesMissingTargets(t *testing.T) {
	tests := []struct {
		name      string
		path      []string
		articleID uint32
		wantErr   error
	}{
		{name: "missing category", path: []string{"Missing"}, articleID: 1, wantErr: errNotNewsCategory},
		{name: "missing category in a bundle", path: []string{"Archive", "Missing"}, articleID: 1, wantErr: errNotNewsCategory},
		{name: "missing bundle", path: []string{"Missing", "Deeper"}, articleID: 1, wantErr: errNotNewsCategory},
		{name: "bundle", path: []string{"Archive"}, articleID: 1, wantErr: errNotNewsCategory},
		{name: "missing article", path: []string{"General"}, articleID: 99},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tn := newTestThreadedNews(t)
			before := readNewsFile(t, tn)

			err := tn.DeleteArticle(tt.path, tt.articleID, false)
			require.Error(t, err)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			}

			assert.Equal(t, before, readNewsFile(t, tn), "a refused delete must not rewrite the news file")
			require.NoError(t, tn.Reload())
			assert.Len(t, tn.GetCategories(nil), 2)
			assert.Len(t, tn.GetCategories([]string{"Archive"}), 1)
			assert.NotNil(t, tn.GetArticle([]string{"General"}, 1))
		})
	}
}

// newsSnapshot returns the news in memory and on disk, to show that a refused change touched neither.
func newsSnapshot(t *testing.T, tn *ThreadedNewsYAML) (memory, disk []byte) {
	t.Helper()
	memory, err := yaml.Marshal(tn.ThreadedNews)
	require.NoError(t, err)
	return memory, readNewsFile(t, tn)
}

func TestThreadedNewsYAML_CreateGroupingRefusesBadParentsAndNames(t *testing.T) {
	tests := []struct {
		name    string
		path    []string
		item    string
		wantErr error
	}{
		{name: "missing parent", path: []string{"Missing"}, item: "New", wantErr: errNewsParentNotBundle},
		{name: "missing parent in a missing bundle", path: []string{"Missing", "Deeper"}, item: "New", wantErr: errNewsParentNotBundle},
		{name: "missing parent in a bundle", path: []string{"Archive", "Missing"}, item: "New", wantErr: errNewsParentNotBundle},
		{name: "inside a category", path: []string{"General"}, item: "New", wantErr: errNewsParentNotBundle},
		{name: "inside a category in a bundle", path: []string{"Archive", "Old News"}, item: "New", wantErr: errNewsParentNotBundle},
		{name: "empty name", item: "", wantErr: errNewsItemName},
		{name: "name over 255 bytes", path: []string{"Archive"}, item: strings.Repeat("n", maxNewsStringBytes+1), wantErr: errNewsItemName},
	}
	for _, tt := range tests {
		for typeName, newType := range map[string][2]byte{"category": newsCategory, "bundle": newsBundle} {
			t.Run(tt.name+"/"+typeName, func(t *testing.T) {
				tn := newTestThreadedNews(t)
				beforeMemory, beforeDisk := newsSnapshot(t, tn)

				require.ErrorIs(t, tn.CreateGrouping(tt.path, tt.item, newType), tt.wantErr)

				afterMemory, afterDisk := newsSnapshot(t, tn)
				assert.Equal(t, beforeMemory, afterMemory)
				assert.Equal(t, beforeDisk, afterDisk, "a refused create must not rewrite the news file")
			})
		}
	}
}

func TestThreadedNewsYAML_CreateGroupingAllowed(t *testing.T) {
	t.Run("name of exactly 255 bytes", func(t *testing.T) {
		tn := newTestThreadedNews(t)
		name := strings.Repeat("n", maxNewsStringBytes)
		require.NoError(t, tn.CreateGrouping([]string{"Archive"}, name, newsCategory))
		require.NoError(t, tn.Reload())
		assert.Equal(t, newsCategory, tn.NewsItem([]string{"Archive", name}).Type)
	})

	t.Run("bundle inside a bundle, then a category inside that", func(t *testing.T) {
		tn := newTestThreadedNews(t)
		require.NoError(t, tn.CreateGrouping([]string{"Archive"}, "Years", newsBundle))
		require.NoError(t, tn.CreateGrouping([]string{"Archive", "Years"}, "2026", newsCategory))
		require.NoError(t, tn.Reload())
		assert.Equal(t, newsCategory, tn.NewsItem([]string{"Archive", "Years", "2026"}).Type)
	})

	t.Run("bundle saved without a SubCats map", func(t *testing.T) {
		tn := newTestThreadedNews(t)
		bundle := tn.ThreadedNews.Categories["Archive"]
		bundle.SubCats = nil
		tn.ThreadedNews.Categories["Archive"] = bundle
		require.NoError(t, tn.CreateGrouping([]string{"Archive"}, "Recent", newsCategory))
		assert.Equal(t, newsCategory, tn.NewsItem([]string{"Archive", "Recent"}).Type)
	})

	t.Run("top level of an empty news file", func(t *testing.T) {
		fp := filepath.Join(t.TempDir(), "ThreadedNews.yaml")
		require.NoError(t, os.WriteFile(fp, []byte("Categories:\n"), 0644))
		tn, err := NewThreadedNewsYAML(fp)
		require.NoError(t, err)
		require.NoError(t, tn.CreateGrouping(nil, "First", newsCategory))
		assert.Equal(t, newsCategory, tn.NewsItem([]string{"First"}).Type)
	})
}

func TestThreadedNewsYAML_DeleteNewsItemRefusesMissingItems(t *testing.T) {
	for _, path := range [][]string{
		{"Missing"},
		{"Archive", "Missing"},
		{"Missing", "Deeper"},
		{"General", "Missing"},
		{"Archive", "Missing", "Deeper"},
	} {
		t.Run(strings.Join(path, "/"), func(t *testing.T) {
			tn := newTestThreadedNews(t)
			beforeMemory, beforeDisk := newsSnapshot(t, tn)

			require.ErrorIs(t, tn.DeleteNewsItem(path), errNewsItemNotFound)
			assert.Zero(t, tn.NewsItem(path))

			afterMemory, afterDisk := newsSnapshot(t, tn)
			assert.Equal(t, beforeMemory, afterMemory)
			assert.Equal(t, beforeDisk, afterDisk, "a refused delete must not rewrite the news file")
		})
	}
}

// When the news file cannot be written, a create or delete must leave the news in memory as it was.
func TestThreadedNewsYAML_GroupingChangesRollBackWhenWriteFails(t *testing.T) {
	unwritable := func(t *testing.T) *ThreadedNewsYAML {
		tn := newTestThreadedNews(t)
		tn.filePath = filepath.Join(t.TempDir(), "missing-dir", "ThreadedNews.yaml")
		return tn
	}

	t.Run("delete a nested item", func(t *testing.T) {
		tn := unwritable(t)
		before, err := yaml.Marshal(tn.ThreadedNews)
		require.NoError(t, err)
		require.Error(t, tn.DeleteNewsItem([]string{"Archive", "Old News"}))
		after, err := yaml.Marshal(tn.ThreadedNews)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	})

	t.Run("create in a bundle", func(t *testing.T) {
		tn := unwritable(t)
		before, err := yaml.Marshal(tn.ThreadedNews)
		require.NoError(t, err)
		require.Error(t, tn.CreateGrouping([]string{"Archive"}, "Recent", newsCategory))
		after, err := yaml.Marshal(tn.ThreadedNews)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	})
}

// The article a caller is given is its own: a post that links the category anew does not change
// it under the caller.
func TestThreadedNewsYAML_GetArticleReturnsACopy(t *testing.T) {
	tn := newTestThreadedNews(t)

	before := tn.GetArticle([]string{"General"}, 1)
	require.NotNil(t, before)
	links := *before
	require.NoError(t, tn.PostArticle([]string{"General"}, 0, NewsArticle{Title: "Next"}))
	require.NoError(t, tn.PostArticle([]string{"General"}, 1, NewsArticle{Title: "Reply"}))

	assert.Equal(t, links, *before)
	assert.NotEqual(t, links.FirstChildArt, tn.GetArticle([]string{"General"}, 1).FirstChildArt)
}

// An article that the file names and leaves empty is dropped when the file is loaded.
func TestThreadedNewsYAML_LoadsAnEmptyArticle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ThreadedNews.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`Categories:
  General:
    Type: [0, 3]
    Name: General
    Articles:
      1: null
      2:
        Title: Kept
`), 0o644))

	tn, err := NewThreadedNewsYAML(path)
	require.NoError(t, err)
	assert.Nil(t, tn.GetArticle([]string{"General"}, 1))
	require.NotNil(t, tn.GetArticle([]string{"General"}, 2))
}

// An article numbered 0, which only a file edited by hand holds, is kept under the next number
// of its category. As number 0 it was its own parent, and listing the category never ended.
func TestThreadedNewsYAML_LoadsAnArticleNumberedZero(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ThreadedNews.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`Categories:
  General:
    Type: [0, 3]
    Name: General
    Articles:
      0:
        Title: Zero
      1:
        Title: One
      2:
        Title: Reply to one
        ParentArt: [0, 0, 0, 1]
  Bundle:
    Type: [0, 2]
    Name: Bundle
    SubCats:
      Only:
        Type: [0, 3]
        Name: Only
        LastArticleID: 7
        Articles:
          0:
            Title: Alone
`), 0o644))

	tn, err := NewThreadedNewsYAML(path)
	require.NoError(t, err)

	titles := func(newsPath ...string) (titles []string) {
		list, err := tn.ListArticles(newsPath)
		require.NoError(t, err)
		for _, art := range list.Articles {
			require.NotZero(t, art.ID)
			titles = append(titles, art.Title)
		}
		return titles
	}
	assert.Equal(t, []string{"One", "Reply to one", "Zero"}, titles("General"))
	assert.Nil(t, tn.GetArticle([]string{"General"}, 0))
	require.NotNil(t, tn.GetArticle([]string{"General"}, 3))
	assert.Equal(t, "Zero", tn.GetArticle([]string{"General"}, 3).Title)
	// A number that the category has given is not given again.
	assert.Equal(t, []string{"Alone"}, titles("Bundle", "Only"))
	require.NotNil(t, tn.GetArticle([]string{"Bundle", "Only"}, 8))

	// The next post takes the number after it, and the file written holds no article 0.
	require.NoError(t, tn.PostArticle([]string{"General"}, 3, NewsArticle{Title: "Reply to zero"}))
	assert.Equal(t, []string{"One", "Reply to one", "Zero", "Reply to zero"}, titles("General"))
	require.NoError(t, tn.DeleteArticle([]string{"General"}, 3, true))
	assert.Equal(t, []string{"One", "Reply to one"}, titles("General"))

	tn, err = NewThreadedNewsYAML(path)
	require.NoError(t, err)
	assert.Equal(t, []string{"One", "Reply to one"}, titles("General"))
	assert.Equal(t, []string{"Alone"}, titles("Bundle", "Only"))
	assert.NotContains(t, tn.ThreadedNews.Categories["General"].Articles, uint32(0))
	assert.EqualValues(t, 4, tn.ThreadedNews.Categories["General"].LastArticleID)
}
