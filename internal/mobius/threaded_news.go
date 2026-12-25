package mobius

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"

	"github.com/jhalter/hotline"
	"gopkg.in/yaml.v3"
)

type ThreadedNewsYAML struct {
	ThreadedNews ThreadedNews

	filePath string

	mu sync.Mutex
}

func NewThreadedNewsYAML(filePath string) (*ThreadedNewsYAML, error) {
	tn := &ThreadedNewsYAML{filePath: filePath}

	err := tn.Reload()

	return tn, err
}

var (
	// errNewsParentNotBundle is returned when a category or bundle would be created anywhere but
	// the top level or inside an existing bundle.
	errNewsParentNotBundle = errors.New("news parent path is not an existing bundle")
	// errNewsItemName is returned for a category or bundle name that is empty, or longer than
	// the one-byte length the category list gives it.
	errNewsItemName = errors.New("news item name is empty or longer than 255 bytes")
	// errNewsItemExists is returned when a new category or bundle has the name of another item.
	errNewsItemExists = errors.New("news item already exists")
	// errNewsItemNotFound is returned when the item at a news path does not exist.
	errNewsItemNotFound = errors.New("news item not found")
)

func (n *ThreadedNewsYAML) CreateGrouping(newsPath []string, name string, t [2]byte) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	if name == "" || len(name) > maxNewsStringBytes {
		return errNewsItemName
	}
	cats, err := n.bundleContentsLocked(newsPath)
	if err != nil {
		return err
	}
	if _, exists := cats[name]; exists {
		return fmt.Errorf("%w: %q", errNewsItemExists, name)
	}
	cats[name] = NewsGrouping{
		Name:     name,
		Type:     t,
		Articles: map[uint32]*NewsArticle{},
		SubCats:  make(map[string]NewsGrouping),
	}

	if err := n.writeFile(); err != nil {
		delete(cats, name)
		return err
	}

	return nil
}

// bundleContentsLocked returns the map of items inside the bundle at newsPath, or the top level
// when newsPath is empty, so a new item can be added to it. The caller must hold n.mu.
func (n *ThreadedNewsYAML) bundleContentsLocked(newsPath []string) (map[string]NewsGrouping, error) {
	if len(newsPath) == 0 {
		if n.ThreadedNews.Categories == nil {
			n.ThreadedNews.Categories = make(map[string]NewsGrouping)
		}
		return n.ThreadedNews.Categories, nil
	}
	parent, name, bundle, ok := n.feedCategoryLocked(newsPath)
	if !ok || bundle.Type != newsBundle {
		return nil, errNewsParentNotBundle
	}
	if bundle.SubCats == nil {
		bundle.SubCats = make(map[string]NewsGrouping)
		parent[name] = bundle
	}
	return bundle.SubCats, nil
}

// NewsItem returns the item at newsPath, or a zero value when there is none.
func (n *ThreadedNewsYAML) NewsItem(newsPath []string) NewsGrouping {
	n.mu.Lock()
	defer n.mu.Unlock()

	_, _, item, _ := n.feedCategoryLocked(newsPath)
	return item
}

func (n *ThreadedNewsYAML) DeleteNewsItem(newsPath []string) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	cats, name, item, ok := n.feedCategoryLocked(newsPath)
	if !ok {
		return errNewsItemNotFound
	}
	delete(cats, name)

	if err := n.writeFile(); err != nil {
		cats[name] = item
		return err
	}

	return nil
}

func (n *ThreadedNewsYAML) GetArticle(newsPath []string, articleID uint32) *NewsArticle {
	n.mu.Lock()
	defer n.mu.Unlock()

	var cat NewsGrouping
	cats := n.ThreadedNews.Categories

	for _, fp := range newsPath {
		cat = cats[fp]
		cats = cats[fp].SubCats
	}

	art := cat.Articles[articleID]
	if art == nil {
		return nil
	}

	return art
}

func (n *ThreadedNewsYAML) GetCategories(paths []string) []NewsGrouping {
	n.mu.Lock()
	defer n.mu.Unlock()

	var categories []NewsGrouping
	for _, c := range n.getCatByPath(paths) {
		categories = append(categories, c)
	}

	slices.SortFunc(categories, func(a, b NewsGrouping) int {
		return cmp.Compare(
			a.Name,
			b.Name,
		)
	})

	return categories
}

func (n *ThreadedNewsYAML) getCatByPath(paths []string) map[string]NewsGrouping {
	cats := n.ThreadedNews.Categories
	for _, path := range paths {
		cats = cats[path].SubCats
	}

	return cats
}

// errNotNewsCategory is returned when articles are listed in, posted to or deleted from a path that is
// not an existing news category. The category is never created: only News Create Category may do that.
var errNotNewsCategory = errors.New("news path is not an existing news category")

// errNewsArticleFieldTooLong is returned for a title or poster name that does not fit in the
// 1-byte length the article list encodes it with.
var errNewsArticleFieldTooLong = errors.New("news article title or poster exceeds 255 bytes")

func (n *ThreadedNewsYAML) PostArticle(newsPath []string, parentArticleID uint32, article NewsArticle) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	binary.BigEndian.PutUint32(article.ParentArt[:], parentArticleID)

	if len(newsPath) == 0 {
		return fmt.Errorf("invalid news path")
	}

	if len(article.Title) > maxNewsStringBytes || len(article.Poster) > maxNewsStringBytes {
		return errNewsArticleFieldTooLong
	}

	cats, catName, cat, ok := n.feedCategoryLocked(newsPath)
	if !ok || cat.Type != newsCategory {
		return errNotNewsCategory
	}

	// Initialize Articles map if nil (e.g., from old YAML files)
	if cat.Articles == nil {
		cat.Articles = make(map[uint32]*NewsArticle)
	}

	parentID := parentArticleID
	if parentID != 0 && cat.Articles[parentID] == nil {
		return fmt.Errorf("parent article %d does not exist", parentID)
	}

	nextID, _, err := nextNewsArticleID(cat.Articles)
	if err != nil {
		return err
	}

	// Refuse the post if the category's article list would no longer fit in its 2-byte field.
	cat.Articles[nextID] = &article
	if err := validateNewsArticleListSize(cat.Articles); err != nil {
		delete(cat.Articles, nextID)
		return err
	}
	linkArticles(cat.Articles)

	cats[catName] = cat

	if err := n.writeFile(); err != nil {
		delete(cat.Articles, nextID)
		linkArticles(cat.Articles)
		cats[catName] = cat
		return err
	}

	return nil
}

// DeleteArticle deletes an article. With recursive, every reply below it goes too; otherwise its
// replies move up to the article that it was itself a reply to, or to the top.
func (n *ThreadedNewsYAML) DeleteArticle(newsPath []string, articleID uint32, recursive bool) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	if len(newsPath) == 0 {
		return fmt.Errorf("invalid news path")
	}

	cats, catName, cat, ok := n.feedCategoryLocked(newsPath)
	if !ok || cat.Type != newsCategory {
		return errNotNewsCategory
	}
	if cat.Articles[articleID] == nil {
		return fmt.Errorf("news article %d does not exist", articleID)
	}

	// Work on a copy, so that a failed write changes nothing.
	oldCat := cat
	cat.Articles = articlesWithout(oldCat.Articles, articleID, recursive)
	cats[catName] = cat

	if err := n.writeFile(); err != nil {
		cats[catName] = oldCat
		return err
	}

	return nil
}

// articlesWithout returns a copy of articles without the article id, linked up again as if it had
// never been posted. See DeleteArticle for what becomes of its replies.
func articlesWithout(articles map[uint32]*NewsArticle, id uint32, recursive bool) map[uint32]*NewsArticle {
	replies := map[uint32][]uint32{}
	for replyID, art := range articles {
		parentID := binary.BigEndian.Uint32(art.ParentArt[:])
		replies[parentID] = append(replies[parentID], replyID)
	}

	deleted := map[uint32]bool{id: true}
	if recursive {
		for pending := []uint32{id}; len(pending) > 0; pending = pending[1:] {
			for _, replyID := range replies[pending[0]] {
				if !deleted[replyID] {
					deleted[replyID] = true
					pending = append(pending, replyID)
				}
			}
		}
	}

	kept := make(map[uint32]*NewsArticle, len(articles))
	for keptID, art := range articles {
		if !deleted[keptID] {
			artCopy := *art
			kept[keptID] = &artCopy
		}
	}

	// The parent may itself be missing: older versions left replies to deleted articles behind.
	newParent := articles[id].ParentArt
	if kept[binary.BigEndian.Uint32(newParent[:])] == nil {
		newParent = [4]byte{}
	}
	for _, replyID := range replies[id] {
		if art := kept[replyID]; art != nil {
			art.ParentArt = newParent
		}
	}

	linkArticles(kept)
	return kept
}

// linkArticles sets each article's links as Hotline Server 1.9.1 does: previous and next are the
// neighbours among the articles with the same parent, in the order they were posted, and the first
// child is the oldest reply. A reply whose parent is gone counts as a top-level article.
func linkArticles(articles map[uint32]*NewsArticle) {
	for _, art := range articles {
		art.PrevArt, art.NextArt, art.FirstChildArt = [4]byte{}, [4]byte{}, [4]byte{}
	}

	lastSibling := map[uint32]uint32{}
	for _, id := range slices.Sorted(maps.Keys(articles)) {
		art := articles[id]
		parentID := binary.BigEndian.Uint32(art.ParentArt[:])
		parent := articles[parentID]
		if parent == nil || parent == art {
			parentID, parent = 0, nil
		}
		if prevID, ok := lastSibling[parentID]; ok {
			binary.BigEndian.PutUint32(art.PrevArt[:], prevID)
			binary.BigEndian.PutUint32(articles[prevID].NextArt[:], id)
		} else if parent != nil {
			binary.BigEndian.PutUint32(parent.FirstChildArt[:], id)
		}
		lastSibling[parentID] = id
	}
}

// linkGroupings links the articles of every category in groupings, bundles included. Files written
// by earlier versions chained all of a category's articles together whatever their parent.
func linkGroupings(groupings map[string]NewsGrouping) {
	for _, g := range groupings {
		if len(g.Articles) > 0 {
			linkArticles(g.Articles)
		}
		linkGroupings(g.SubCats)
	}
}

// ListArticles returns the articles in the category at newsPath, or errNotNewsCategory if there is
// no category there.
func (n *ThreadedNewsYAML) ListArticles(newsPath []string) (hotline.NewsArticleList, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	_, _, cat, ok := n.feedCategoryLocked(newsPath)
	if !ok || cat.Type != newsCategory {
		return hotline.NewsArticleList{}, errNotNewsCategory
	}

	return cat.articleList()
}

func (n *ThreadedNewsYAML) Reload() error {
	n.mu.Lock()
	defer n.mu.Unlock()

	fh, err := os.Open(n.filePath)
	if err != nil {
		return err
	}
	defer func() { _ = fh.Close() }()

	n.ThreadedNews = ThreadedNews{}

	if err := yaml.NewDecoder(fh).Decode(&n.ThreadedNews); err != nil {
		return err
	}
	linkGroupings(n.ThreadedNews.Categories)

	return nil
}

func (n *ThreadedNewsYAML) writeFile() error {
	out, err := yaml.Marshal(&n.ThreadedNews)
	if err != nil {
		return err
	}

	// Define a temporary file path in the same directory.
	tempFilePath := n.filePath + ".tmp"

	// Write the marshaled YAML to the temporary file.
	if err := os.WriteFile(tempFilePath, out, 0644); err != nil {
		return fmt.Errorf("write to temporary file: %v", err)
	}

	// Atomically rename the temporary file to the final file path.
	if err := os.Rename(tempFilePath, n.filePath); err != nil {
		return fmt.Errorf("rename temporary file to final file: %v", err)
	}

	return nil
}
