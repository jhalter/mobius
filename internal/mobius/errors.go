package mobius

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// The messages below are those of Hotline Server 1.9.1, word for word, including its slips. Where
// that server says nothing because it has no such rule or feature, the message is our own; those
// are together at the end.
//
// Messages with a %s are filled in by ClientConn.errText, which also gives the quotation marks the
// encoding that clients use.
const (
	// ErrMsgUnknownTransaction answers a request of a type the server does not handle.
	ErrMsgUnknownTransaction = "Unknown transaction type!"

	// Permissions
	ErrMsgNotAllowedParticipateChat      = "You are not allowed to participate in chat."
	ErrMsgNotAllowedSendPrivateMsg       = "You are not allowed to send private messages."
	ErrMsgNotAllowedCreateChat           = "You are not allowed to create a new chat."
	ErrMsgNotAllowedBroadcast            = "You are not allowed to broadcast."
	ErrMsgNotAllowedGetClientInfo        = "You are not allowed to get client information."
	ErrMsgNotAllowedDisconnectUsers      = "You are not allowed to disconnect users."
	ErrMsgNotAllowedReadMessageBoard     = "You are not allowed to read news from the message board."
	ErrMsgNotAllowedPostMessageBoard     = "You are not allowed to post news to the message board."
	ErrMsgNotAllowedCreateAccounts       = "You are not allowed to create new accounts."
	ErrMsgNotAllowedDeleteAccounts       = "You are not allowed to delete accounts."
	ErrMsgNotAllowedGetAccount           = "You are not allowed to get account information."
	ErrMsgNotAllowedModifyAccounts       = "You are not allowed to modify account information."
	ErrMsgNotAllowedAdministerAccounts   = "You are not allowed to administer accounts."
	ErrMsgNotAllowedReadArticles         = "You are not allowed to read articles."
	ErrMsgNotAllowedPostArticles         = "You are not allowed to post articles."
	ErrMsgNotAllowedDeleteArticles       = "You are not allowed to delete articles."
	ErrMsgNotAllowedCreateNewsBundles    = "You are not allowed to create news bundles."
	ErrMsgNotAllowedDeleteNewsBundles    = "You are not allowed to delete news bundles."
	ErrMsgNotAllowedCreateNewsCategories = "You are not allowed to create news categories."
	ErrMsgNotAllowedDeleteNewsCategories = "You are not allowed to delete news categories."
	ErrMsgNotAllowedDownloadFiles        = "You are not allowed to download files."
	ErrMsgNotAllowedDownloadFolders      = "You are not allowed to download folders."
	ErrMsgNotAllowedUploadFiles          = "You are not allowed to upload files."
	ErrMsgNotAllowedUploadFolders        = "You are not allowed to upload folders."
	ErrMsgNotAllowedDeleteFiles          = "You are not allowed to delete files."
	ErrMsgNotAllowedDeleteFolders        = "You are not allowed to delete folders."
	ErrMsgNotAllowedCreateFolders        = "You are not allowed to create folders."
	ErrMsgNotAllowedSetCommentsFiles     = "You are not allowed set comments for files."
	ErrMsgNotAllowedSetCommentsFolders   = "You are not allowed set comments for folders."
	ErrMsgNotAllowedRenameFiles          = "You are not allowed to rename files."
	ErrMsgNotAllowedRenameFolders        = "You are not allowed to rename folders."
	ErrMsgNotAllowedRenameDropBoxes      = "You are not allowed to rename drop boxes."
	ErrMsgNotAllowedMoveFiles            = "You are not allowed to move files."
	ErrMsgNotAllowedMoveFolders          = "You are not allowed to move folders."
	ErrMsgNotAllowedMakeAliases          = "You are not allowed to make aliases."

	// Users, messages and chat
	ErrMsgClientInfoNotFound    = "Cannot get info for the specified client because it does not exist."
	ErrMsgUserProtectedTemplate = "You are not allowed to disconnect user “%s” (user is protected)."
	ErrMsgDoesNotAcceptTemplate = "%s does not accept %s."
	ErrMsgMessageNotSent        = "Couldn't send your message because the client is not connected to this server."
	ErrMsgChatClosed            = "Cannot join private chat because it has been closed already."
	ErrMsgTemporaryBan          = "You are temporarily banned on this server."
	ErrMsgPermanentBan          = "You are permanently banned on this server."

	// Accounts
	ErrMsgAccountDeleted          = "You are logged in with an account which was deleted."
	ErrMsgAccountMoreAccess       = "Cannot create account with more access than yourself."
	ErrMsgSaveAccounts            = "Error saving list of accounts."
	ErrMsgAccountNotFoundTemplate = "No account with login “%s”."
	ErrMsgAccountExistsTemplate   = "Cannot create account “%s” because there is already an account with that login."
	ErrMsgCreateAccountTemplate   = "Cannot create account “%s”:\r%s"
	ErrMsgModifyAccountTemplate   = "Cannot modify account “%s”:\r%s"
	ErrMsgDeleteAccountTemplate   = "Cannot delete account “%s”:\r%s"

	// Files and folders
	ErrMsgFileListNotFound             = "Cannot get file list because the specified folder could not be found."
	ErrMsgFileInfoNotFoundTemplate     = "Cannot get info because there is no file/folder named “%s”."
	ErrMsgSetFileInfoNotFoundTemplate  = "Cannot set info because there is no file/folder named “%s”."
	ErrMsgSetFileInfoTemplate          = "Cannot set info for “%s”:\r%s"
	ErrMsgDeleteFileNotFoundTemplate   = "Cannot delete “%s” because it does not exist or cannot be found."
	ErrMsgDeleteFileTemplate           = "Cannot delete “%s”:\r%s"
	ErrMsgMoveNotFoundTemplate         = "Cannot move because there is no file/folder named “%s”."
	ErrMsgMoveFolderNotFoundTemplate   = "Cannot move “%s” because the destination folder could not be found."
	ErrMsgMoveConflictTemplate         = "Cannot move “%s” because there is already a file/folder in the destination folder with the same name."
	ErrMsgMoveIntoItselfTemplate       = "Cannot move “%s” into itself or into a subfolder of itself."
	ErrMsgMoveTemplate                 = "Cannot move “%s”:\r%s"
	ErrMsgCreateFolderNotFoundTemplate = "Cannot create folder “%s” because the enclosing folder could not be found."
	ErrMsgCreateFolderConflictTemplate = "Cannot create folder “%s” because there is already a file or folder with that name."
	ErrMsgCreateFolderTemplate         = "Cannot create folder “%s”:\r%s"
	ErrMsgAliasNotFoundTemplate        = "Cannot make alias because there is no file/folder named “%s”."
	ErrMsgAliasFolderNotFoundTemplate  = "Cannot make alias of “%s” because the destination folder could not be found."
	ErrMsgAliasConflictTemplate        = "Cannot make alias of “%s” because there is already a file/folder in the destination folder with the same name."
	ErrMsgAliasTemplate                = "Cannot make alias of “%s”:\r%s"
	ErrMsgDownloadNotFoundTemplate     = "Cannot download because there is no file named “%s”."
	ErrMsgDownloadDropBoxTemplate      = "Cannot download “%s” because it is in a drop box."
	ErrMsgDownloadFldrNotFoundTemplate = "Cannot download because there is no folder named “%s”."
	ErrMsgDownloadFldrDropBoxTemplate  = "Cannot download “%s” because you are not permitted to access drop boxes."
	ErrMsgUploadFolderNotFoundTemplate = "Cannot accept upload of the %s “%s” because the specified folder could not be found."
	ErrMsgUploadRestrictedTemplate     = "Cannot accept upload of the %s “%s” because you are only allowed to upload to the “Uploads” folder."
	ErrMsgFileUploadConflictTemplate   = "Cannot accept upload because there is already a file named “%s”. Try choosing a different name."
	ErrMsgFolderUploadConflictTemplate = "Cannot accept upload because there is already a folder named “%s”. Try choosing a different name."
	ErrMsgResumeFolderMissingTemplate  = "Cannot resume upload of the folder “%s” because it does not exist."
	ErrMsgResumeFileMissingTemplate    = "Cannot resume upload of the file “%s” because it does not exist."
	ErrMsgResumeUploadCompleteTemplate = "Cannot resume upload of the file “%s” because it is already fully transfered."
	ErrMsgUploadTemplate               = "Cannot accept upload of “%s”:\r%s"

	// Threaded news
	ErrMsgNewsFolderNotFound             = "Cannot get news list because the specified folder could not be found."
	ErrMsgNewsListInvalid                = "Cannot get news list because an invalid category was specified."
	ErrMsgArticleListNotFound            = "Cannot get article list because the specified category could not be found."
	ErrMsgArticleCategoryNotFound        = "Cannot get article data because the specified category could not be found."
	ErrMsgArticleNotFound                = "Cannot get article data because an invalid category was specified."
	ErrMsgPostArticleCategoryNotFound    = "Cannot post article because the specified category could not be found."
	ErrMsgPostArticleInvalid             = "Cannot post article because invalid data was specified."
	ErrMsgDeleteArticleCategoryNotFound  = "Cannot delete article because the specified category could not be found."
	ErrMsgDeleteArticleInvalid           = "Cannot delete article because an invalid category or item was specified."
	ErrMsgDeleteNewsItemNotFound         = "Cannot delete news item because it could not be found."
	ErrMsgDeleteNewsItem                 = "News item could not be deleted."
	ErrMsgCreateBundleNotFoundTemplate   = "Cannot create news bundle “%s” because the enclosing bundle could not be found."
	ErrMsgCreateBundleConflictTemplate   = "Cannot create news bundle “%s” because there is already an item or bundle with that name."
	ErrMsgCreateBundleTemplate           = "Cannot create bundle “%s”:\r%s"
	ErrMsgCreateCategoryNotFoundTemplate = "Cannot create news category “%s” because the enclosing bundle could not be found."
	ErrMsgCreateCategoryConflictTemplate = "Cannot create news category “%s” because there is already an item or bundle with that name."
	ErrMsgCreateCategoryTemplate         = "Cannot create news category “%s”:\r%s"

	// Our own messages, for what the original server allows, lacks or cannot run into.
	ErrMsgReplyTooLarge           = "The server's reply is too large to send."
	ErrMsgGrantMoreAccess         = "Cannot give an account access that you do not have."
	ErrMsgAccountMorePriv         = "Cannot change or delete an account that has access you do not have."
	ErrMsgInvalidLogin            = "Logins must be 1 to 128 characters and cannot contain / \\ : or control characters."
	ErrMsgNotAllowedViewDropBoxes = "You are not allowed to view drop boxes."
	ErrMsgStillUploadingTemplate  = "Cannot change “%s” because it is still being uploaded."
	ErrMsgSaveBan                 = "Error saving ban. User was not disconnected."
	ErrMsgDownloadFile            = "Error downloading file."
	ErrMsgDownloadFolder          = "Error downloading folder."
	ErrMsgDownloadQueueFull       = "Too many of your downloads are waiting in the queue. Wait for one to start, then try again."
	ErrMsgUploadFile              = "Error uploading file."
	ErrMsgUploadFolder            = "Error uploading folder."
	ErrMsgFileResumeData          = "Invalid file resume data."
	ErrMsgInvalidChatID           = "Invalid chat ID."
	ErrMsgGetUserList             = "Error getting user list."
	ErrMsgJoinChat                = "Error joining chat."
	ErrMsgPostNews                = "Error posting news."
	ErrMsgPostNewsTooBig          = "Your news post was not accepted because it was too big."
	ErrMsgReadMessageBoard        = "Error reading message board."
	ErrMsgNewsArticleTitleTooLong = "Cannot post news article because the title is too long."
	ErrMsgNewsCategoryFull        = "Cannot post news article because this news category is full."
)

// errText fills in the names in an error message. The message is put in the encoding that clients
// use; the names come from requests or accounts, so they are in it already.
func (cc *ClientConn) errText(message string, names ...any) string {
	encoded, err := cc.TextEncoder().String(message)
	if err != nil {
		encoded = message
	}
	return fmt.Sprintf(encoded, names...)
}

// failureReason describes a failed file operation in the words of the original server, which
// follow messages such as "Cannot move “x”:". The second line is the number of the text in the
// server's own list and, where known, the Mac OS error.
func failureReason(err error) string {
	switch {
	case errors.Is(err, os.ErrExist):
		return "A file or folder with the specified name already exists.\rID 4/115 [-48]"
	case errors.Is(err, os.ErrNotExist):
		return "Specified file or folder does not exist.\rID 4/102"
	case errors.Is(err, os.ErrPermission):
		return "User does not have permission to change the specified file or folder.\rID 4/118"
	case errors.Is(err, syscall.ENOSPC):
		return "Not enough disk space.  Try deleting unwanted files to free up more space.\rID 4/101"
	case errors.Is(err, errors.ErrUnsupported):
		return "Disk does not support operation.\rID 4/110"
	case errors.Is(err, ErrInvalidPath), errors.Is(err, syscall.ENAMETOOLONG):
		return "A bad file or folder name was specified.\rID 4/119"
	default:
		return "An unknown file system error has occured.\rID 4/100"
	}
}
