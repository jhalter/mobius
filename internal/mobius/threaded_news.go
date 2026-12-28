package mobius

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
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
	// As on Hotline Server 1.9.1, a name that differs from another only in case is taken.
	if _, exists := newsKey(cats, name); exists {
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
		key, _ := newsKey(cats, fp)
		cat = cats[key]
		cats = cat.SubCats
	}

	art := cat.Articles[articleID]
	if art == nil {
		return nil
	}

	// A copy: a post links the articles of its category anew, and the caller reads this one
	// without the lock.
	copied := *art
	return &copied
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
		key, _ := newsKey(cats, path)
		cats = cats[key].SubCats
	}

	return cats
}

// newsKey returns the name under which items holds the item called name. As on Hotline Server
// 1.9.1 the case of a name does not matter. A name that matches exactly wins over one that
// differs in case, which files of earlier versions may hold beside it.
func newsKey(items map[string]NewsGrouping, name string) (string, bool) {
	if _, ok := items[name]; ok {
		return name, true
	}
	var found string
	var ok bool
	for key := range items {
		if strings.EqualFold(key, name) && (!ok || key < found) {
			found, ok = key, true
		}
	}
	return found, ok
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

	// As on Hotline Server 1.9.1, a reply to an article that is not there starts a thread.
	if cat.Articles[parentArticleID] == nil {
		article.ParentArt = [4]byte{}
	}
	article.PrevArt, article.NextArt, article.FirstChildArt = [4]byte{}, [4]byte{}, [4]byte{}

	oldCat := cat
	nextID, err := cat.nextArticleID()
	if err != nil {
		return err
	}

	// Refuse the post if the category's article list would no longer fit in its 2-byte field.
	cat.Articles[nextID] = &article
	if err := validateNewsArticleListSize(cat.Articles); err != nil {
		delete(cat.Articles, nextID)
		return err
	}
	// The new article has no links yet, so it comes last among the replies to its parent.
	linkArticles(cat.Articles)

	cats[catName] = cat

	if err := n.writeFile(); err != nil {
		delete(cat.Articles, nextID)
		linkArticles(cat.Articles)
		cats[catName] = oldCat
		return err
	}

	return nil
}

// DeleteArticle deletes an article. With recursive, every reply below it goes too; otherwise its
// first reply takes its place: see articlesWithout.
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

	// Work on a copy, so that a failed write changes nothing. The number of the article is not
	// given again.
	oldCat := cat
	cat.LastArticleID = max(cat.LastArticleID, slices.Max(slices.Collect(maps.Keys(cat.Articles))))
	cat.Articles = articlesWithout(oldCat.Articles, articleID, recursive)
	cats[catName] = cat

	if err := n.writeFile(); err != nil {
		cats[catName] = oldCat
		return err
	}

	return nil
}

// articlesWithout returns a copy of articles without the article id. With recursive its replies
// go with it. Otherwise, as on Hotline Server 1.9.1, the thread stays one thread: the first reply
// takes the article's place, and the other replies become replies to that one, after those it
// already has.
func articlesWithout(articles map[uint32]*NewsArticle, id uint32, recursive bool) map[uint32]*NewsArticle {
	replies := threads(articles)

	kept := make(map[uint32]*NewsArticle, len(articles))
	for keptID, art := range articles {
		artCopy := *art
		kept[keptID] = &artCopy
	}

	parentID := binary.BigEndian.Uint32(kept[id].ParentArt[:])
	if kept[parentID] == nil || parentID == id {
		parentID = 0 // older versions left replies to deleted articles behind
	}
	place := slices.Index(replies[parentID], id)

	if orphans := replies[id]; recursive || len(orphans) == 0 {
		replies[parentID] = slices.Delete(replies[parentID], place, place+1)
		for pending := []uint32{id}; len(pending) > 0; pending = pending[1:] {
			if recursive {
				pending = append(pending, replies[pending[0]]...)
			}
			delete(replies, pending[0])
			delete(kept, pending[0])
		}
	} else {
		heir := orphans[0]
		replies[parentID][place] = heir
		binary.BigEndian.PutUint32(kept[heir].ParentArt[:], parentID)
		for _, orphan := range orphans[1:] {
			binary.BigEndian.PutUint32(kept[orphan].ParentArt[:], heir)
		}
		replies[heir] = append(replies[heir], orphans[1:]...)
		delete(replies, id)
		delete(kept, id)
	}

	setLinks(kept, replies)
	return kept
}

// threads returns the replies to each article, and under 0 the articles that are replies to
// none, in their order. The order is the one the articles' links give; an article the links do
// not reach, such as one just posted, comes after those they do, by number. A reply whose parent
// is gone counts as a reply to none.
func threads(articles map[uint32]*NewsArticle) map[uint32][]uint32 {
	byParent := map[uint32][]uint32{}
	for _, id := range slices.Sorted(maps.Keys(articles)) {
		parentID := binary.BigEndian.Uint32(articles[id].ParentArt[:])
		if articles[parentID] == nil || parentID == id {
			parentID = 0
		}
		byParent[parentID] = append(byParent[parentID], id)
	}

	replies := make(map[uint32][]uint32, len(byParent))
	for parentID, ids := range byParent {
		const sibling, listed = 1, 2
		state := make(map[uint32]int, len(ids))
		for _, id := range ids {
			state[id] = sibling
		}

		// The first is the one the parent names, or else the one that follows none of the others.
		var first uint32
		if parent := articles[parentID]; parent != nil {
			first = binary.BigEndian.Uint32(parent.FirstChildArt[:])
		}
		if state[first] == 0 {
			for _, id := range ids {
				if state[binary.BigEndian.Uint32(articles[id].PrevArt[:])] == 0 {
					first = id
					break
				}
			}
		}

		ordered := make([]uint32, 0, len(ids))
		for id := first; state[id] == sibling; id = binary.BigEndian.Uint32(articles[id].NextArt[:]) {
			ordered = append(ordered, id)
			state[id] = listed
		}
		for _, id := range ids {
			if state[id] == sibling {
				ordered = append(ordered, id)
			}
		}
		replies[parentID] = ordered
	}
	return replies
}

// setLinks sets each article's links from replies, the order threads returns: previous and next
// are the neighbours among the replies to the same article, and the first child is the first
// reply. An article whose parent is gone is given no parent.
func setLinks(articles map[uint32]*NewsArticle, replies map[uint32][]uint32) {
	for _, art := range articles {
		art.PrevArt, art.NextArt, art.FirstChildArt = [4]byte{}, [4]byte{}, [4]byte{}
	}
	for parentID, ids := range replies {
		for i, id := range ids {
			art := articles[id]
			binary.BigEndian.PutUint32(art.ParentArt[:], parentID)
			if i > 0 {
				binary.BigEndian.PutUint32(art.PrevArt[:], ids[i-1])
			} else if parentID != 0 {
				binary.BigEndian.PutUint32(articles[parentID].FirstChildArt[:], id)
			}
			if i < len(ids)-1 {
				binary.BigEndian.PutUint32(art.NextArt[:], ids[i+1])
			}
		}
	}
}

// linkArticles puts the articles' links in order as Hotline Server 1.9.1 keeps them, with any
// article they do not yet reach added after its siblings. Files written by earlier versions
// chained all of a category's articles together whatever their parent: those come out in the
// order of their numbers.
func linkArticles(articles map[uint32]*NewsArticle) {
	setLinks(articles, threads(articles))
}

// linkGroupings links the articles of every category in groupings as they are loaded, bundles
// included.
func linkGroupings(groupings map[string]NewsGrouping) {
	for name, g := range groupings {
		// An article the file leaves empty is none.
		maps.DeleteFunc(g.Articles, func(_ uint32, article *NewsArticle) bool { return article == nil })
		// Articles are numbered from 1: in an article's links 0 stands for none, so an article
		// numbered 0 would be its own parent, and listing its replies would never end. No
		// version has given an article that number, but a file edited by hand may. Such an
		// article is kept under the category's next number.
		if article, ok := g.Articles[0]; ok {
			delete(g.Articles, 0)
			if id, err := g.nextArticleID(); err == nil {
				g.Articles[id] = article
				groupings[name] = g // keeps the number as given
			}
		}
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
	out, err := marshalYAML(&n.ThreadedNews)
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
