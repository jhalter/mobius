package mobius

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jhalter/hotline"
)

// HandleTranOldPostNews posts to the flat news (message board).
//
// Access: News Post Article (21)
//
// Fields used in the request:
//   - 101 Data  Required - News post content
//
// Fields used in the reply: None
func HandleTranOldPostNews(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessNewsPostArt) {
		return cc.NewErrReply(t, ErrMsgNotAllowedPostMessageBoard)
	}

	if len(t.Field(hotline.FieldData).Data) > maxBoardPostLen {
		return cc.NewErrReply(t, ErrMsgPostNewsTooBig)
	}

	cfg := cc.Server.liveConfig()
	newsDateTemplate := NewsDateFormat
	if cfg.NewsDateFormat != "" {
		newsDateTemplate = cfg.NewsDateFormat
	}

	newsTemplate := NewsTemplate
	if cfg.NewsDelimiter != "" {
		newsTemplate = cfg.NewsDelimiter
	}

	newsPost := fmt.Sprintf(newsTemplate+"\r", cc.GetUserName(), time.Now().Format(newsDateTemplate), t.Field(hotline.FieldData).Data)
	newsPost = strings.ReplaceAll(newsPost, "\n", "\r")

	_, err := cc.Server.MessageBoard.Write([]byte(newsPost))
	if err != nil {
		cc.Logger.Error("error writing news post", "err", err)
		return cc.NewErrReply(t, ErrMsgPostNews)
	}

	// As on Hotline Server 1.9.1, the poster has the reply before the post comes back to them.
	res = append(res, cc.NewReply(t))

	// Notify clients of the new post, skipping those not allowed to read the message board.
	for _, c := range cc.Server.presentClients() {
		if c.Authorize(hotline.AccessNewsReadArt) {
			res = append(res, NewTransaction(hotline.TranNewMsg, c.ID, hotline.NewField(hotline.FieldData, []byte(newsPost))))
		}
	}

	return res
}

// HandleGetNewsCatNameList gets the list of category names at the specified news path.
//
// Fields used in the request:
//   - 325 News path  Optional
//
// Fields used in the reply:
//   - 323 News category list data  Repeated - Category information
func HandleGetNewsCatNameList(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessNewsReadArt) {
		return cc.NewErrReply(t, ErrMsgNotAllowedReadArticles)
	}

	pathStrs, err := t.Field(hotline.FieldNewsPath).DecodeNewsPath()
	if err != nil {
		cc.Logger.Error("get news path", "err", err)
		return cc.NewErrReply(t, ErrMsgNewsFolderNotFound)
	}

	// Only a bundle has a list, and the top level, which always exists. As on Hotline Server
	// 1.9.1 a category is no more a folder than an item that is not there.
	if len(pathStrs) > 0 && cc.Server.ThreadedNewsMgr.NewsItem(pathStrs).Type != newsBundle {
		return cc.NewErrReply(t, ErrMsgNewsFolderNotFound)
	}

	// A client that gave no version at login is sent the older form of the list, as Hotline
	// Server 1.9.1 sends it: a byte for the kind of item and its name.
	oldForm := fieldNumber(cc.Version) == 0

	var fields []hotline.Field
	for _, cat := range cc.Server.ThreadedNewsMgr.GetCategories(pathStrs) {
		if oldForm {
			kind := byte(10)
			if cat.Type == newsBundle {
				kind = 1
			}
			fields = append(fields, hotline.NewField(hotline.FieldNewsCatListData, append([]byte{kind}, cat.Name...)))
			continue
		}
		b, err := cat.listEntry().MarshalBinary()
		if err != nil {
			cc.Logger.Error("get news categories", "err", err)
			return cc.NewErrReply(t, ErrMsgNewsListInvalid)
		}

		fields = append(fields, hotline.NewField(hotline.FieldNewsCatListData15, b))
	}

	return append(res, cc.NewReply(t, fields...))
}

// createGroupingErrMsg maps an error from creating a news bundle or category to the reply sent to
// the client. As in the original server, an empty name counts as one that is taken.
func (cc *ClientConn) createGroupingErrMsg(err error, name, notFound, conflict, failed string) string {
	switch {
	case errors.Is(err, errNewsParentNotBundle):
		return cc.errText(notFound, name)
	case errors.Is(err, errNewsItemExists), name == "":
		return cc.errText(conflict, name)
	case errors.Is(err, errNewsItemName):
		err = ErrInvalidPath
	}
	return cc.errText(failed, name, failureReason(err))
}

// HandleNewNewsCat creates a new news category on the server.
//
// Access: News Create Category (34)
//
// Fields used in the request:
//   - 322 News category name  Required
//   - 325 News path           Required
//
// Fields used in the reply: None
func HandleNewNewsCat(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessNewsCreateCat) {
		return cc.NewErrReply(t, ErrMsgNotAllowedCreateNewsCategories)
	}

	name := string(t.Field(hotline.FieldNewsCatName).Data)
	pathStrs, err := t.Field(hotline.FieldNewsPath).DecodeNewsPath()
	if err != nil {
		cc.Logger.Error("new news category: decode news path", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgCreateCategoryNotFoundTemplate, name))
	}

	err = cc.Server.ThreadedNewsMgr.CreateGrouping(pathStrs, name, newsCategory)
	if err != nil {
		cc.Logger.Error("error creating news category", "err", err)
		return cc.NewErrReply(t, cc.createGroupingErrMsg(err, name, ErrMsgCreateCategoryNotFoundTemplate, ErrMsgCreateCategoryConflictTemplate, ErrMsgCreateCategoryTemplate))
	}

	return []Transaction{cc.NewReply(t)}
}

// HandleNewNewsFldr creates a new news folder on the server.
//
// Access: News Create Folder (36)
//
// Fields used in the request:
//   - 201 File name   Required
//   - 325 News path   Required
//
// Fields used in the reply: None
func HandleNewNewsFldr(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessNewsCreateFldr) {
		return cc.NewErrReply(t, ErrMsgNotAllowedCreateNewsBundles)
	}

	name := string(t.Field(hotline.FieldFileName).Data)
	pathStrs, err := t.Field(hotline.FieldNewsPath).DecodeNewsPath()
	if err != nil {
		cc.Logger.Error("new news folder: decode news path", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgCreateBundleNotFoundTemplate, name))
	}

	err = cc.Server.ThreadedNewsMgr.CreateGrouping(pathStrs, name, newsBundle)
	if err != nil {
		cc.Logger.Error("error creating news bundle", "err", err)
		return cc.NewErrReply(t, cc.createGroupingErrMsg(err, name, ErrMsgCreateBundleNotFoundTemplate, ErrMsgCreateBundleConflictTemplate, ErrMsgCreateBundleTemplate))
	}

	return append(res, cc.NewReply(t))
}

// HandleGetNewsArtNameList gets the list of article names at the specified news path.
//
// Fields used in the request:
//   - 325 News path  Optional
//
// Fields used in the reply:
//   - 321 News article list data  Optional
func HandleGetNewsArtNameList(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessNewsReadArt) {
		return cc.NewErrReply(t, ErrMsgNotAllowedReadArticles)
	}

	pathStrs, err := t.Field(hotline.FieldNewsPath).DecodeNewsPath()
	if err != nil {
		cc.Logger.Error("get news article list: decode news path", "err", err)
		return cc.NewErrReply(t, ErrMsgArticleListNotFound)
	}

	nald, err := cc.Server.ThreadedNewsMgr.ListArticles(pathStrs)
	if errors.Is(err, errNotNewsCategory) {
		return cc.NewErrReply(t, ErrMsgArticleListNotFound)
	}
	if err != nil {
		cc.Logger.Error("get news article list: list articles", "err", err)
		return cc.NewErrReply(t, ErrMsgNewsListInvalid)
	}

	// Each article is listed with the flavor it was posted with.
	b, err := encodeArticleList(nald, func(id uint32) string {
		if art := cc.Server.ThreadedNewsMgr.GetArticle(pathStrs, id); art != nil {
			return art.flavor()
		}
		return hotline.NewsFlavor
	})
	if err != nil {
		cc.Logger.Error("get news article list: read article list data", "err", err)
		return cc.NewErrReply(t, ErrMsgNewsListInvalid)
	}

	return append(res, cc.NewReply(t, hotline.NewField(hotline.FieldNewsArtListData, b)))
}

// HandleGetNewsArtData requests information about a specific news article.
//
// Access: News Read Article (20)
//
// Fields used in the request:
//   - 325 News path                 Required
//   - 326 News article ID           Required
//   - 327 News article data flavor  Required
//
// Fields used in the reply:
//   - 328 News article title        Article title
//   - 329 News article poster       Author
//   - 330 News article date         Publication date
//   - 331 Previous article ID       ID of previous article
//   - 332 Next article ID           ID of next article
//   - 335 Parent article ID         ID of parent article
//   - 336 First child article ID    ID of first reply
//   - 327 News article data flavor  Should be "text/plain"
//   - 333 News article data         Optional - Article content
func HandleGetNewsArtData(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessNewsReadArt) {
		return cc.NewErrReply(t, ErrMsgNotAllowedReadArticles)
	}

	newsPath, err := t.Field(hotline.FieldNewsPath).DecodeNewsPath()
	if err != nil {
		cc.Logger.Error("get news article: decode news path", "err", err)
		return cc.NewErrReply(t, ErrMsgArticleCategoryNotFound)
	}

	art := cc.Server.ThreadedNewsMgr.GetArticle(newsPath, fieldNumber(t.Field(hotline.FieldNewsArtID).Data))
	if art == nil {
		if cc.Server.ThreadedNewsMgr.NewsItem(newsPath).Type != newsCategory {
			return cc.NewErrReply(t, ErrMsgArticleCategoryNotFound)
		}
		return cc.NewErrReply(t, ErrMsgArticleNotFound)
	}

	// As on Hotline Server 1.9.1, an article is given only in the flavor it was posted with,
	// named byte for byte. Unlike there, a request that names none is given the article: Mobius
	// clients up to v0.10.0 sent none.
	if asked := t.Field(hotline.FieldNewsArtDataFlav).Data; asked != nil && string(asked) != art.flavor() {
		return cc.NewErrReply(t, ErrMsgArticleNotFound)
	}

	// The fields are in the order of Hotline Server 1.9.1, the article numbers in two bytes when
	// they fit.
	link := func(id hotline.FieldType, article [4]byte) hotline.Field {
		return hotline.NewField(id, beNum(binary.BigEndian.Uint32(article[:])))
	}
	fields := []hotline.Field{
		hotline.NewField(hotline.FieldNewsArtData, []byte(art.Data)),
		link(hotline.FieldNewsArtPrevArt, art.PrevArt),
		link(hotline.FieldNewsArtNextArt, art.NextArt),
		link(hotline.FieldNewsArtParentArt, art.ParentArt),
		link(hotline.FieldNewsArt1stChildArt, art.FirstChildArt),
	}
	if art.Title != "" { // the original servers leave an empty title out
		fields = append(fields, hotline.NewField(hotline.FieldNewsArtTitle, []byte(art.Title)))
	}
	res = append(res, cc.NewReply(t, append(fields,
		hotline.NewField(hotline.FieldNewsArtPoster, []byte(art.Poster)),
		hotline.NewField(hotline.FieldNewsArtDataFlav, []byte(art.flavor())),
		hotline.NewField(hotline.FieldNewsArtDate, art.Date[:]),
	)...))
	return res
}

// HandleDelNewsItem deletes an existing news item from the server.
//
// Access: News Delete Folder (37) or News Delete Category (35)
//
// Fields used in the request:
//   - 325 News path  Required
//
// Fields used in the reply: None
func HandleDelNewsItem(cc *ClientConn, t *Transaction) (res []Transaction) {
	pathStrs, err := t.Field(hotline.FieldNewsPath).DecodeNewsPath()
	if err != nil || len(pathStrs) == 0 {
		cc.Logger.Error("delete news item: invalid news path", "err", err)
		return cc.NewErrReply(t, ErrMsgDeleteNewsItemNotFound)
	}

	switch cc.Server.ThreadedNewsMgr.NewsItem(pathStrs).Type {
	case [2]byte{}: // It is not there, or was saved without a type, which counts as a bundle.
		if !cc.Authorize(hotline.AccessNewsDeleteFldr) {
			return cc.NewErrReply(t, ErrMsgDeleteNewsItemNotFound)
		}
	case newsCategory:
		if !cc.Authorize(hotline.AccessNewsDeleteCat) {
			return cc.NewErrReply(t, ErrMsgNotAllowedDeleteNewsCategories)
		}
	default:
		if !cc.Authorize(hotline.AccessNewsDeleteFldr) {
			return cc.NewErrReply(t, ErrMsgNotAllowedDeleteNewsBundles)
		}
	}

	err = cc.Server.ThreadedNewsMgr.DeleteNewsItem(pathStrs)
	if errors.Is(err, errNewsItemNotFound) {
		return cc.NewErrReply(t, ErrMsgDeleteNewsItemNotFound)
	}
	if err != nil {
		cc.Logger.Error("delete news item", "err", err)
		return cc.NewErrReply(t, ErrMsgDeleteNewsItem)
	}

	return append(res, cc.NewReply(t))
}

// HandleDelNewsArt deletes a specific news article.
//
// Access: News Delete Article (33)
//
// Fields used in the request:
//   - 325 News path                       Required
//   - 326 News article ID                 Required
//   - 337 News article – recursive delete Optional - Delete child articles (1) or not (0)
//
// Fields used in the reply: None
func HandleDelNewsArt(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessNewsDeleteArt) {
		return cc.NewErrReply(t, ErrMsgNotAllowedDeleteArticles)

	}

	pathStrs, err := t.Field(hotline.FieldNewsPath).DecodeNewsPath()
	if err != nil {
		cc.Logger.Error("delete news article: decode news path", "err", err)
		return cc.NewErrReply(t, ErrMsgDeleteArticleCategoryNotFound)
	}
	if len(pathStrs) == 0 {
		return cc.NewErrReply(t, ErrMsgDeleteArticleCategoryNotFound) // no path names no category
	}

	articleID, err := t.Field(hotline.FieldNewsArtID).DecodeInt()
	if err != nil {
		cc.Logger.Error("delete news article: decode article ID", "err", err)
		return cc.NewErrReply(t, ErrMsgDeleteArticleInvalid)
	}

	// Without the field, only the article itself goes.
	recurse, _ := t.Field(hotline.FieldNewsArtRecurseDel).DecodeInt()
	deleteRecursive := recurse == 1

	err = cc.Server.ThreadedNewsMgr.DeleteArticle(pathStrs, uint32(articleID), deleteRecursive)
	if err != nil {
		cc.Logger.Error("error deleting news article", "err", err)
		if errors.Is(err, errNotNewsCategory) {
			return cc.NewErrReply(t, ErrMsgDeleteArticleCategoryNotFound)
		}
		return cc.NewErrReply(t, ErrMsgDeleteArticleInvalid)
	}

	return []Transaction{cc.NewReply(t)}
}

// HandlePostNewsArt posts a new news article on the server.
//
// Access: News Post Article (21)
//
// Fields used in the request:
//   - 325 News path                 Required
//   - 326 News article ID           ID of the parent article
//   - 328 News article title        Required
//   - 334 News article flags        Optional
//   - 327 News article data flavor  Currently "text/plain"
//   - 333 News article data         Required
//
// Fields used in the reply: None
func HandlePostNewsArt(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessNewsPostArt) {
		return cc.NewErrReply(t, ErrMsgNotAllowedPostArticles)
	}

	pathStrs, err := t.Field(hotline.FieldNewsPath).DecodeNewsPath()
	if err != nil || len(pathStrs) == 0 {
		cc.Logger.Error("post news article: invalid news path", "err", err)
		return cc.NewErrReply(t, ErrMsgPostArticleCategoryNotFound)
	}

	// Without the field, or with the number of an article that is not there, the article starts
	// a thread, as on Hotline Server 1.9.1.
	parentArticleID := fieldNumber(t.Field(hotline.FieldNewsArtID).Data)

	// An article has a text. Hotline Server 1.9.1 answers the same, though it goes on to list
	// such a post.
	if len(t.Field(hotline.FieldNewsArtData).Data) == 0 {
		if cc.Server.ThreadedNewsMgr.NewsItem(pathStrs).Type != newsCategory {
			return cc.NewErrReply(t, ErrMsgPostArticleCategoryNotFound)
		}
		return cc.NewErrReply(t, ErrMsgPostArticleInvalid)
	}

	// The flavor is kept as it was sent, up to the 31 bytes Hotline Server 1.9.1 keeps. A post
	// without one is text/plain.
	flavor := t.Field(hotline.FieldNewsArtDataFlav).Data
	flavor = flavor[:min(len(flavor), maxNewsFlavorBytes)]
	if string(flavor) == hotline.NewsFlavor {
		flavor = nil
	}

	// The article list encodes the title with a 1-byte length, so a longer title would corrupt it.
	title := t.Field(hotline.FieldNewsArtTitle).Data
	if len(title) > maxNewsStringBytes {
		return cc.NewErrReply(t, ErrMsgNewsArticleTitleTooLong)
	}

	err = cc.Server.ThreadedNewsMgr.PostArticle(
		pathStrs,
		parentArticleID,
		NewsArticle{
			Title:  string(title),
			Poster: newsPosterName(cc.GetUserName()),
			Date:   hotline.NewNewsTime(time.Now()),
			Data:   string(t.Field(hotline.FieldNewsArtData).Data),
			Flavor: string(flavor),
			Flags:  fieldNumber(t.Field(hotline.FieldNewsArtFlags).Data),
		},
	)
	if errors.Is(err, errNewsArticleListTooLarge) {
		return cc.NewErrReply(t, ErrMsgNewsCategoryFull)
	}
	if err != nil {
		cc.Logger.Error("error posting news article", "err", err)
		if errors.Is(err, errNotNewsCategory) {
			return cc.NewErrReply(t, ErrMsgPostArticleCategoryNotFound)
		}
		return cc.NewErrReply(t, ErrMsgPostArticleInvalid)
	}

	return append(res, cc.NewReply(t))
}

// newsPosterName returns the poster name stored with a news article: the user's nickname, cut to
// the 255 bytes the article list's 1-byte length can encode. The nickname is not chosen per post,
// so it is cut rather than refusing the post. A valid UTF-8 name is cut on a character boundary.
func newsPosterName(name []byte) string {
	poster := string(name)
	if len(poster) <= maxNewsStringBytes {
		return poster
	}
	if utf8.ValidString(poster) {
		return truncateUTF8(poster, maxNewsStringBytes)
	}
	return poster[:maxNewsStringBytes]
}

// HandleGetMsgs returns the flat news data (message board content).
//
// Fields used in the request: None
//
// Fields used in the reply:
//   - 101 Data  Message text
func HandleGetMsgs(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessNewsReadArt) {
		return cc.NewErrReply(t, ErrMsgNotAllowedReadMessageBoard)
	}

	_, _ = cc.Server.MessageBoard.Seek(0, 0)

	newsData, err := io.ReadAll(cc.Server.MessageBoard)
	if err != nil {
		cc.Logger.Error("Error reading messageboard", "err", err)
		return cc.NewErrReply(t, ErrMsgReadMessageBoard)
	}

	// A reply field holds 64 KiB. New posts are added at the top, so a longer board is cut at the
	// end of the last post that fits, which drops the oldest ones.
	newsData, cut := fitFieldText(newsData, cc.Server.messageBoardPostEnd())
	if cut {
		cc.Server.messageBoardCut.Do(func() {
			cc.Logger.Warn("The message board is longer than a client can be sent; only the newest posts are shown",
				"limit_bytes", maxFieldData)
		})
	}

	if len(newsData) == 0 {
		return append(res, cc.NewReply(t)) // as the original servers reply while the board is empty
	}
	return append(res, cc.NewReply(t, hotline.NewField(hotline.FieldData, newsData)))
}

// messageBoardPostEnd returns the text that ends each message board post: what follows the post
// body in the post template, as it is stored.
func (s *Server) messageBoardPostEnd() []byte {
	template := NewsTemplate
	if delimiter := s.liveConfig().NewsDelimiter; delimiter != "" {
		template = delimiter
	}
	body := strings.LastIndex(template, "%s")
	if body < 0 {
		return nil
	}
	end := template[body+len("%s"):] + "\r"
	return []byte(strings.ReplaceAll(end, "\n", "\r"))
}
