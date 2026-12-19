package mobius

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"

	"github.com/jhalter/mobius/hotline"
	"gopkg.in/yaml.v3"
)

type ThreadedNewsYAML struct {
	ThreadedNews hotline.ThreadedNews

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
		return fmt.Errorf("news item %q already exists", name)
	}
	cats[name] = hotline.NewsCategoryListData15{
		Name:     name,
		Type:     t,
		Articles: map[uint32]*hotline.NewsArtData{},
		SubCats:  make(map[string]hotline.NewsCategoryListData15),
	}

	if err := n.writeFile(); err != nil {
		delete(cats, name)
		return err
	}

	return nil
}

// bundleContentsLocked returns the map of items inside the bundle at newsPath, or the top level
// when newsPath is empty, so a new item can be added to it. The caller must hold n.mu.
func (n *ThreadedNewsYAML) bundleContentsLocked(newsPath []string) (map[string]hotline.NewsCategoryListData15, error) {
	if len(newsPath) == 0 {
		if n.ThreadedNews.Categories == nil {
			n.ThreadedNews.Categories = make(map[string]hotline.NewsCategoryListData15)
		}
		return n.ThreadedNews.Categories, nil
	}
	parent, name, bundle, ok := n.feedCategoryLocked(newsPath)
	if !ok || bundle.Type != hotline.NewsBundle {
		return nil, errNewsParentNotBundle
	}
	if bundle.SubCats == nil {
		bundle.SubCats = make(map[string]hotline.NewsCategoryListData15)
		parent[name] = bundle
	}
	return bundle.SubCats, nil
}

// NewsItem returns the item at newsPath, or a zero value when there is none.
func (n *ThreadedNewsYAML) NewsItem(newsPath []string) hotline.NewsCategoryListData15 {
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

func (n *ThreadedNewsYAML) GetArticle(newsPath []string, articleID uint32) *hotline.NewsArtData {
	n.mu.Lock()
	defer n.mu.Unlock()

	var cat hotline.NewsCategoryListData15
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

func (n *ThreadedNewsYAML) GetCategories(paths []string) []hotline.NewsCategoryListData15 {
	n.mu.Lock()
	defer n.mu.Unlock()

	var categories []hotline.NewsCategoryListData15
	for _, c := range n.getCatByPath(paths) {
		categories = append(categories, c)
	}

	slices.SortFunc(categories, func(a, b hotline.NewsCategoryListData15) int {
		return cmp.Compare(
			a.Name,
			b.Name,
		)
	})

	return categories
}

func (n *ThreadedNewsYAML) getCatByPath(paths []string) map[string]hotline.NewsCategoryListData15 {
	cats := n.ThreadedNews.Categories
	for _, path := range paths {
		cats = cats[path].SubCats
	}

	return cats
}

// errNotNewsCategory is returned when an article is posted to or deleted from a path that is not an
// existing news category. The category is never created: only News Create Category may do that.
var errNotNewsCategory = errors.New("news path is not an existing news category")

// errNewsArticleFieldTooLong is returned for a title or poster name that does not fit in the
// 1-byte length the article list encodes it with.
var errNewsArticleFieldTooLong = errors.New("news article title or poster exceeds 255 bytes")

func (n *ThreadedNewsYAML) PostArticle(newsPath []string, parentArticleID uint32, article hotline.NewsArtData) error {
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
	if !ok || cat.Type != hotline.NewsCategory {
		return errNotNewsCategory
	}

	// Initialize Articles map if nil (e.g., from old YAML files)
	if cat.Articles == nil {
		cat.Articles = make(map[uint32]*hotline.NewsArtData)
	}

	parentID := parentArticleID
	if parentID != 0 && cat.Articles[parentID] == nil {
		return fmt.Errorf("parent article %d does not exist", parentID)
	}

	nextID, prevID, err := nextNewsArticleID(cat.Articles)
	if err != nil {
		return err
	}
	hasPrev := prevID != 0
	if hasPrev {
		binary.BigEndian.PutUint32(article.PrevArt[:], prevID)
	}

	// Refuse the post if the category's article list would no longer fit in its 2-byte field.
	cat.Articles[nextID] = &article
	if err := validateNewsArticleListSize(cat.Articles); err != nil {
		delete(cat.Articles, nextID)
		return err
	}

	var oldNextArt [4]byte
	if hasPrev {
		// Save old value for rollback
		oldNextArt = cat.Articles[prevID].NextArt

		// Set next article Type
		binary.BigEndian.PutUint32(cat.Articles[prevID].NextArt[:], nextID)
	}

	// Update parent article with first child reply
	setFirstChild := false
	if parentID != 0 {
		parentArt := cat.Articles[parentID]

		if parentArt.FirstChildArt == [4]byte{0, 0, 0, 0} {
			setFirstChild = true
			binary.BigEndian.PutUint32(parentArt.FirstChildArt[:], nextID)
		}
	}

	cats[catName] = cat

	if err := n.writeFile(); err != nil {
		delete(cat.Articles, nextID)
		if hasPrev {
			cat.Articles[prevID].NextArt = oldNextArt
		}
		if setFirstChild {
			cat.Articles[parentID].FirstChildArt = [4]byte{}
		}
		cats[catName] = cat
		return err
	}

	return nil
}

func (n *ThreadedNewsYAML) DeleteArticle(newsPath []string, articleID uint32, _ bool) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	//if recursive {
	//	// TODO: Handle delete recursive
	//}

	if len(newsPath) == 0 {
		return fmt.Errorf("invalid news path")
	}

	_, _, cat, ok := n.feedCategoryLocked(newsPath)
	if !ok || cat.Type != hotline.NewsCategory {
		return errNotNewsCategory
	}

	oldArticle, ok := cat.Articles[articleID]
	if !ok {
		return fmt.Errorf("news article %d does not exist", articleID)
	}
	delete(cat.Articles, articleID)

	if err := n.writeFile(); err != nil {
		cat.Articles[articleID] = oldArticle
		return err
	}

	return nil
}

func (n *ThreadedNewsYAML) ListArticles(newsPath []string) (hotline.NewsArtListData, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	var cat hotline.NewsCategoryListData15
	cats := n.ThreadedNews.Categories

	for _, fp := range newsPath {
		cat = cats[fp]
		cats = cats[fp].SubCats
	}

	return cat.GetNewsArtListData()
}

func (n *ThreadedNewsYAML) Reload() error {
	n.mu.Lock()
	defer n.mu.Unlock()

	fh, err := os.Open(n.filePath)
	if err != nil {
		return err
	}
	defer func() { _ = fh.Close() }()

	n.ThreadedNews = hotline.ThreadedNews{}

	return yaml.NewDecoder(fh).Decode(&n.ThreadedNews)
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
