package mobius

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"

	"github.com/jhalter/hotline"
)

// fileTypeFLDR is the type code of a folder.
const fileTypeFLDR hotline.FourCC = "fldr"

// HandleGetFileInfo requests file information from the server.
//
// Fields used in the request:
//   - 201 File name   Required
//   - 202 File path   Optional
//
// Fields used in the reply:
//   - 201 File name           File name
//   - 205 File type string    Friendly file type description
//   - 206 File creator string Friendly creator description
//   - 210 File comment        Comment string
//   - 213 File type           File type signature
//   - 208 File create date    Creation date
//   - 209 File modify date    Modification date
//   - 207 File size           File size
func HandleGetFileInfo(cc *ClientConn, t *Transaction) (res []Transaction) {
	fileName := t.Field(hotline.FieldFileName).Data
	filePath := t.Field(hotline.FieldFilePath).Data

	fullFilePath, err := ReadItemPath(cc.FileRoot(), filePath, fileName, cc.TextDecoder())
	if err != nil {
		cc.Logger.Error("get file info: read path", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgFileInfoNotFoundTemplate, string(fileName)))
	}

	store := cc.ReadFileStore()
	fw, err := NewFile(store, fullFilePath, 0)
	if errors.Is(err, ErrDropBoxAccess) {
		// As on the original servers, anyone who can see a Drop Box in a file list can have the
		// info of the folder itself. What is in it stays out of sight.
		if !cc.listsDropBox(fullFilePath) {
			return cc.NewErrReply(t, ErrMsgNotAllowedViewDropBoxes)
		}
		store = cc.Server.FS
		fw, err = NewFile(store, fullFilePath, 0)
	}
	if err == nil {
		_, err = fw.DataFile()
	}
	if err != nil && isDeadAlias(store, fullFilePath) {
		// All that the original servers tell of an alias whose item is gone.
		return append(res, cc.NewReply(t,
			hotline.NewField(hotline.FieldFileTypeString, []byte("Unattached Alias")),
			hotline.NewField(hotline.FieldFileCreatorString, []byte("n/a")),
			hotline.NewField(hotline.FieldFileType, []byte(fileTypeAlias)),
			hotline.NewField(hotline.FieldFileName, fileName),
		))
	}
	if err != nil {
		cc.Logger.Error("get file info: open file", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgFileInfoNotFoundTemplate, string(fileName)))
	}

	encodedName, err := encodeName(cc.TextEncoder(), fw.Name)
	if err != nil {
		cc.Logger.Error("get file info: encode name", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgFileInfoNotFoundTemplate, string(fileName)))
	}

	// As on the original servers, an alias is described as the item it leads to, comment and all,
	// and its type says that it is an alias.
	typeNote := ""
	if target, ok := aliasTarget(store, fullFilePath); ok {
		if original, err := NewFile(store, target, 0); err == nil {
			fw, typeNote = original, " (alias)"
		}
	}

	fw.markIncomplete()

	typeString := fw.Ffo.Info.FriendlyType() + typeNote
	if typeNote != "" && fw.Ffo.Info.TypeSignature == fileTypeFLDR {
		typeString = "Folder Alias"
	}

	// The fields are in the order of the original servers, which differs for a file and a folder.
	fileType := hotline.NewField(hotline.FieldFileType, []byte(fw.Ffo.Info.TypeSignature))
	names := []hotline.Field{
		hotline.NewField(hotline.FieldFileTypeString, []byte(typeString)),
		hotline.NewField(hotline.FieldFileCreatorString, []byte(creatorName(&fw.Ffo.Info))),
	}
	var fields []hotline.Field
	if fw.Ffo.Info.TypeSignature != fileTypeFLDR {
		// Only a file has a size: in two bytes when it fits in them.
		fields = append(append([]hotline.Field{fileType}, names...), hotline.NewField(hotline.FieldFileSize, beNum(fw.TotalSize())))
	} else {
		fields = append(names, fileType)
	}
	fields = append(fields,
		hotline.NewField(hotline.FieldFileName, []byte(encodedName)),
		hotline.NewField(hotline.FieldFileCreateDate, fw.Ffo.Info.CreateDate[:]),
		hotline.NewField(hotline.FieldFileModifyDate, fw.Ffo.Info.ModifyDate[:]),
	)

	// Include the optional FileComment field if there is a comment.
	if len(fw.Ffo.Info.Comment) != 0 {
		fields = append(fields, hotline.NewField(hotline.FieldFileComment, fw.Ffo.Info.Comment))
	}

	return append(res, cc.NewReply(t, fields...))
}

// creatorName returns the name that Get Info shows for a file's creator. The original server shows
// the name of the application, which for a text file is SimpleText (ttxt). TTXT is the code that
// this server gave to files without a known extension before it built against hotline v0.4.0, and
// information forks stored then still hold it.
func creatorName(info *hotline.InfoFork) string {
	if strings.EqualFold(string(info.CreatorSignature), "ttxt") {
		return "SimpleText"
	}
	// A folder has no creator: the original servers say so without the space that pads the code.
	return strings.TrimRight(info.FriendlyCreator(), " ")
}

// HandleSetFileInfo sets information for the specified file on the server.
//
// Access: Set File Comment (28) or Set Folder Comment (29)
//
// Fields used in the request:
//   - 201 File name      Required
//   - 202 File path      Optional
//   - 211 File new name  Optional
//   - 210 File comment   Optional
//
// Fields used in the reply: None
func HandleSetFileInfo(cc *ClientConn, t *Transaction) (res []Transaction) {
	fileName := t.Field(hotline.FieldFileName).Data
	filePath := t.Field(hotline.FieldFilePath).Data
	fileNewName := t.Field(hotline.FieldFileNewName).Data
	// As on the original servers, an empty new name leaves the name as it is.
	if len(fileNewName) == 0 {
		fileNewName = nil
	}

	notFound := func() []Transaction {
		return cc.NewErrReply(t, cc.errText(ErrMsgSetFileInfoNotFoundTemplate, string(fileName)))
	}
	failed := func(err error) []Transaction {
		return cc.NewErrReply(t, cc.errText(ErrMsgSetFileInfoTemplate, string(fileName), failureReason(err)))
	}

	fullFilePath, err := ReadItemPath(cc.FileRoot(), filePath, fileName, cc.TextDecoder())
	if err != nil {
		cc.Logger.Error("set file info: read path", "err", err)
		return notFound()
	}
	defer cc.Server.lockMoves()()
	if err := cc.CheckDropBoxChange(fullFilePath); err != nil {
		if fileNewName != nil && isDropBox(string(fileName)) {
			return cc.NewErrReply(t, ErrMsgNotAllowedRenameDropBoxes)
		}
		return cc.NewErrReply(t, ErrMsgNotAllowedViewDropBoxes)
	}

	fi, err := cc.Server.FS.Stat(fullFilePath)
	partial := errors.Is(err, os.ErrNotExist)
	if partial {
		fi, err = cc.Server.FS.Stat(fullFilePath + IncompleteFileSuffix)
	}
	if err != nil {
		cc.Logger.Error("set file info: stat file", "err", err)
		return notFound()
	}
	if partial && cc.Server.uploads.active(fullFilePath) {
		return cc.NewErrReply(t, cc.errText(ErrMsgStillUploadingTemplate, string(fileName)))
	}
	// A folder keeps its name while something is uploaded into it, or into a folder that it is
	// in: the upload would end at a path that is gone, and leave its file whole under a partial
	// file's name.
	if fileNewName != nil && fi.IsDir() && cc.Server.uploads.activeIn(fullFilePath) {
		return cc.NewErrReply(t, cc.errText(ErrMsgStillUploadingTemplate, string(fileName)))
	}

	// A bad new name is refused before a comment is saved.
	var decodedNewName, fullNewFilePath string
	if fileNewName != nil {
		// File.Move joins this directly to the destination directory, so it must be a single
		// component.
		decodedNewName, err = decodeName(cc.TextDecoder(), fileNewName)
		if err != nil {
			cc.Logger.Error("set file info: decode new name", "err", err)
			return failed(err)
		}
		fullNewFilePath, err = ReadPath(cc.FileRoot(), filePath, fileNewName, cc.TextDecoder())
		if err != nil {
			cc.Logger.Error("set file info: read new name path", "err", err)
			return failed(err)
		}
	}

	hlFile, err := NewFile(cc.Server.FS, fullFilePath, 0)
	if err != nil {
		cc.Logger.Error("set file info: open file", "err", err)
		return notFound()
	}
	// saveComment saves the comment the request has, if it has one. It returns the reply to
	// refuse the request with if that fails.
	saveComment := func() []Transaction {
		if t.Field(hotline.FieldFileComment).Data == nil {
			return nil
		}
		switch mode := fi.Mode(); {
		case mode.IsDir():
			if !cc.Authorize(hotline.AccessSetFolderComment) {
				return cc.NewErrReply(t, ErrMsgNotAllowedSetCommentsFolders)
			}
		case mode.IsRegular():
			if !cc.Authorize(hotline.AccessSetFileComment) {
				return cc.NewErrReply(t, ErrMsgNotAllowedSetCommentsFiles)
			}
		}

		// As on the original servers, an alias and its original have one comment: the original's.
		commented := hlFile
		if target, ok := aliasTarget(cc.heldReadFileStore(), fullFilePath); ok && cc.CheckDropBoxChange(target) == nil {
			if original, err := NewFile(cc.Server.FS, target, 0); err == nil {
				commented = original
			}
		}

		if partial {
			commented.unmarkIncomplete()
		}
		if err := commented.Ffo.Info.SetComment(cutText(t.Field(hotline.FieldFileComment).Data, maxFileCommentLen)); err != nil {
			cc.Logger.Error("set file info: set comment", "err", err)
			return failed(err)
		}
		w, err := commented.InfoForkWriter()
		if err != nil {
			cc.Logger.Error("set file info: open info fork writer", "err", err)
			return failed(err)
		}
		err = writeBinary(w, commented.Ffo.Info)
		// Close commits buffered writes and completes object-store uploads before any rename.
		if err = errors.Join(err, w.Close()); err != nil {
			cc.Logger.Error("set file info: write info fork", "err", err)
			return failed(err)
		}
		return nil
	}

	if fileNewName != nil {
		// As on the original servers, the comment is dealt with before the right to rename:
		// someone who may comment but not rename has the comment set and is then refused the
		// rename, and someone who may do neither is told about comments.
		refusal := ""
		switch mode := fi.Mode(); {
		case mode.IsDir() && !cc.Authorize(hotline.AccessRenameFolder):
			refusal = ErrMsgNotAllowedRenameFolders
		case mode.IsRegular() && !cc.Authorize(hotline.AccessRenameFile):
			refusal = ErrMsgNotAllowedRenameFiles
		}
		if refusal != "" {
			if res := saveComment(); res != nil {
				return res
			}
			return cc.NewErrReply(t, refusal)
		}
		// Reject a conflict before saving a comment or renaming any forks. An unchanged name
		// is a no-op, including when accompanying a comment edit.
		// A new name that differs only in case is, where the filesystem ignores case, a name the
		// item itself already has: nothing else is in the way.
		if fullNewFilePath != fullFilePath && !sameItem(cc.Server.FS, fullFilePath, fullNewFilePath) {
			if err := checkFileDestination(cc.Server.FS, path.Dir(fullNewFilePath), decodedNewName); err != nil {
				if !errors.Is(err, os.ErrExist) {
					cc.Logger.Error("set file info: check destination", "err", err)
				}
				return failed(err)
			}
		}
	}

	if res := saveComment(); res != nil {
		return res
	}

	if fileNewName != nil && fullNewFilePath != fullFilePath {
		// Move takes the comment along, which a folder keeps beside it as a file does.
		hlFile.Name = decodedNewName
		if err := hlFile.Move(path.Dir(fullNewFilePath)); err != nil {
			cc.Logger.Error("set file info: rename", "err", err)
			return failed(err)
		}
	}

	res = append(res, cc.NewReply(t))
	return res
}

// HandleDeleteFile deletes the specified file from the server.
//
// Access: Delete File (0) or Delete Folder (6)
//
// Fields used in the request:
//   - 201 File name  Required
//   - 202 File path  Required
//
// Fields used in the reply: None
func HandleDeleteFile(cc *ClientConn, t *Transaction) (res []Transaction) {
	fileName := t.Field(hotline.FieldFileName).Data
	filePath := t.Field(hotline.FieldFilePath).Data

	fullFilePath, err := ReadItemPath(cc.FileRoot(), filePath, fileName, cc.TextDecoder())
	if err != nil {
		cc.Logger.Error("delete file: read path", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgDeleteFileNotFoundTemplate, string(fileName)))
	}
	defer cc.Server.holdMoves()()
	if err := cc.CheckDropBoxChange(fullFilePath); err != nil {
		return cc.NewErrReply(t, ErrMsgNotAllowedViewDropBoxes)
	}

	hlFile, err := NewFile(cc.Server.FS, fullFilePath, 0)
	var fi os.FileInfo
	if err == nil {
		fi, err = hlFile.DataFile()
	}
	if err != nil && isDeadAlias(cc.heldReadFileStore(), fullFilePath) {
		// An alias whose item is gone can still be deleted, as on the original servers. It is
		// deleted with the right to delete files, there being no item to say otherwise.
		if !cc.Authorize(hotline.AccessDeleteFile) {
			return cc.NewErrReply(t, ErrMsgNotAllowedDeleteFiles)
		}
		if err := cc.Server.FS.Remove(fullFilePath); err != nil {
			cc.Logger.Error("delete file: delete dead alias", "err", err)
			return cc.NewErrReply(t, cc.errText(ErrMsgDeleteFileTemplate, string(fileName), failureReason(err)))
		}
		return append(res, cc.NewReply(t))
	}
	if err != nil {
		cc.Logger.Error("delete file: open file", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgDeleteFileNotFoundTemplate, string(fileName)))
	}

	switch mode := fi.Mode(); {
	case mode.IsDir():
		if !cc.Authorize(hotline.AccessDeleteFolder) {
			return cc.NewErrReply(t, ErrMsgNotAllowedDeleteFolders)
		}
	case mode.IsRegular():
		if !cc.Authorize(hotline.AccessDeleteFile) {
			return cc.NewErrReply(t, ErrMsgNotAllowedDeleteFiles)
		}
	}

	if err := hlFile.Delete(); err != nil {
		cc.Logger.Error("delete file: delete", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgDeleteFileTemplate, string(fileName), failureReason(err)))
	}

	res = append(res, cc.NewReply(t))
	return res
}

// HandleMoveFile moves a file from one folder to another on the same server.
//
// Fields used in the request:
//   - 201 File name      Required
//   - 202 File path      Required
//   - 212 File new path  Required - Destination path
//
// Fields used in the reply: None
func HandleMoveFile(cc *ClientConn, t *Transaction) (res []Transaction) {
	fileName := string(t.Field(hotline.FieldFileName).Data)

	filePath, err := ReadItemPath(cc.FileRoot(), t.Field(hotline.FieldFilePath).Data, t.Field(hotline.FieldFileName).Data, cc.TextDecoder())
	if err != nil {
		cc.Logger.Error("move file: read source path", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgMoveNotFoundTemplate, fileName))
	}
	defer cc.Server.lockMoves()()
	if err := cc.CheckDropBoxChange(filePath); err != nil {
		return cc.NewErrReply(t, ErrMsgNotAllowedViewDropBoxes)
	}

	fileNewPath, err := ReadPath(cc.FileRoot(), t.Field(hotline.FieldFileNewPath).Data, nil, cc.TextDecoder())
	if err != nil {
		cc.Logger.Error("move file: read destination path", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgMoveFolderNotFoundTemplate, fileName))
	}

	cc.Logger.Info("Move file", "src", filePath+"/"+fileName, "dst", fileNewPath+"/"+fileName)

	hlFile, err := NewFile(cc.Server.FS, filePath, 0)
	if err != nil {
		cc.Logger.Error("move file: open file", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgMoveNotFoundTemplate, fileName))
	}

	fi, err := hlFile.DataFile()
	if err != nil {
		return cc.NewErrReply(t, cc.errText(ErrMsgMoveNotFoundTemplate, fileName))
	}
	switch mode := fi.Mode(); {
	case mode.IsDir():
		if !cc.Authorize(hotline.AccessMoveFolder) {
			return cc.NewErrReply(t, ErrMsgNotAllowedMoveFolders)
		}
	case mode.IsRegular():
		if !cc.Authorize(hotline.AccessMoveFile) {
			return cc.NewErrReply(t, ErrMsgNotAllowedMoveFiles)
		}
	}
	if _, err := cc.Server.FS.Stat(filePath); errors.Is(err, os.ErrNotExist) && cc.Server.uploads.active(filePath) {
		return cc.NewErrReply(t, cc.errText(ErrMsgStillUploadingTemplate, fileName))
	}
	// Nor does a folder move while something is uploaded into it or into a folder that it is in.
	if fi.IsDir() && cc.Server.uploads.activeIn(filePath) {
		return cc.NewErrReply(t, cc.errText(ErrMsgStillUploadingTemplate, fileName))
	}
	// As on the original servers, moving an item into the folder it is in changes nothing, and is
	// no error.
	if path.Clean(fileNewPath) == path.Dir(path.Clean(filePath)) {
		return append(res, cc.NewReply(t))
	}
	if fi.IsDir() && (fileNewPath == filePath || strings.HasPrefix(fileNewPath, filePath+"/")) {
		return cc.NewErrReply(t, cc.errText(ErrMsgMoveIntoItselfTemplate, fileName))
	}
	if err := checkFileDestination(cc.Server.FS, fileNewPath, hlFile.Name); err != nil {
		if errors.Is(err, os.ErrExist) {
			return cc.NewErrReply(t, cc.errText(ErrMsgMoveConflictTemplate, fileName))
		}
		if errors.Is(err, syscall.ENOTDIR) {
			// The destination is a file, which is no folder to move anything into.
			return cc.NewErrReply(t, cc.errText(ErrMsgMoveFolderNotFoundTemplate, fileName))
		}
		cc.Logger.Error("move file: check destination", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgMoveTemplate, fileName, failureReason(err)))
	}

	if err := hlFile.Move(fileNewPath); err != nil {
		cc.Logger.Error("move file: move", "err", err)
		if errors.Is(err, os.ErrNotExist) { // The item itself was found above.
			return cc.NewErrReply(t, cc.errText(ErrMsgMoveFolderNotFoundTemplate, fileName))
		}
		return cc.NewErrReply(t, cc.errText(ErrMsgMoveTemplate, fileName, failureReason(err)))
	}

	res = append(res, cc.NewReply(t))
	return res
}

// checkFileDestination checks every destination before any mutations, including
// partial uploads and forks that may exist without a completed data file.
func checkFileDestination(store FileStore, directory, name string) error {
	for _, entry := range []string{
		name,
		name + IncompleteFileSuffix,
		fmt.Sprintf(RsrcForkNameTemplate, name),
		fmt.Sprintf(InfoForkNameTemplate, name),
	} {
		destination := path.Join(directory, entry)
		_, err := store.Stat(destination)
		if errors.Is(err, os.ErrNotExist) {
			// Stat follows aliases; a dangling alias still occupies this destination.
			_, err = store.ReadLink(destination)
			if errors.Is(err, errors.ErrUnsupported) {
				continue // Object stores do not support aliases.
			}
		}
		if err == nil {
			return &os.PathError{Op: "check destination", Path: destination, Err: os.ErrExist}
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("check destination %q: %w", destination, err)
		}
	}
	return nil
}

// sameItem reports whether two paths that differ only in the case of their last name are one and
// the same item, as they are on a filesystem that ignores case.
func sameItem(store FileStore, a, b string) bool {
	if path.Dir(a) != path.Dir(b) || !strings.EqualFold(path.Base(a), path.Base(b)) {
		return false
	}
	// A file whose upload has not finished is there under its partial name only.
	for _, suffix := range []string{"", IncompleteFileSuffix} {
		infoA, err := store.Stat(a + suffix)
		if err != nil {
			continue
		}
		infoB, err := store.Stat(b + suffix)
		return err == nil && os.SameFile(infoA, infoB) && !listedApart(store, a, b)
	}
	return false
}

// listedApart reports whether the folder of a and b lists an item under each of the two names,
// which it does only where the filesystem tells case apart. The two are then two items even when
// both lead to one file, as an alias and its original do: renaming one to the name of the other
// would replace it.
func listedApart(store FileStore, a, b string) bool {
	entries, err := store.ReadDir(path.Dir(a))
	if err != nil {
		return true // nothing shows that the new name is free
	}
	listed := func(name string) bool {
		return slices.ContainsFunc(entries, func(entry fs.DirEntry) bool {
			return entry.Name() == name || entry.Name() == name+IncompleteFileSuffix
		})
	}
	return listed(path.Base(a)) && listed(path.Base(b))
}

// HandleNewFolder creates a new folder on the server.
//
// Access: Create Folder (5)
//
// Fields used in the request:
//   - 201 File name  Required
//   - 202 File path  Optional
//
// Fields used in the reply: None
func HandleNewFolder(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessCreateFolder) {
		return cc.NewErrReply(t, ErrMsgNotAllowedCreateFolders)
	}

	// As in the original server, an empty name counts as one that is taken.
	folderName := string(t.Field(hotline.FieldFileName).Data)
	if folderName == "" {
		return cc.NewErrReply(t, cc.errText(ErrMsgCreateFolderConflictTemplate, folderName))
	}

	newFolderPath, err := ReadItemPath(cc.FileRoot(), t.Field(hotline.FieldFilePath).Data, t.Field(hotline.FieldFileName).Data, cc.TextDecoder())
	if err != nil {
		cc.Logger.Error("new folder: read path", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgCreateFolderTemplate, folderName, failureReason(err)))
	}

	// A name is kept whole, where Hotline Server 1.9.1 cuts it to 31 bytes. One too long for the
	// file system is refused below as a bad name.
	if _, err := cc.Server.FS.Stat(newFolderPath); !os.IsNotExist(err) {
		if errors.Is(err, syscall.ENOTDIR) {
			// The path leads through a file, so there is no folder to make this one in.
			return cc.NewErrReply(t, cc.errText(ErrMsgCreateFolderNotFoundTemplate, folderName))
		}
		if errors.Is(err, syscall.ENAMETOOLONG) {
			return cc.NewErrReply(t, cc.errText(ErrMsgCreateFolderTemplate, folderName, failureReason(err)))
		}
		return cc.NewErrReply(t, cc.errText(ErrMsgCreateFolderConflictTemplate, folderName))
	}

	if err := cc.Server.FS.Mkdir(newFolderPath, 0777); err != nil {
		cc.Logger.Error("new folder: create", "err", err)
		if errors.Is(err, os.ErrNotExist) {
			return cc.NewErrReply(t, cc.errText(ErrMsgCreateFolderNotFoundTemplate, folderName))
		}
		return cc.NewErrReply(t, cc.errText(ErrMsgCreateFolderTemplate, folderName, failureReason(err)))
	}

	return append(res, cc.NewReply(t))
}

// HandleGetFileNameList gets the list of file names from the specified folder.
//
// Fields used in the request:
//   - 202 File path  Optional - If not specified, root folder assumed
//
// Fields used in the reply:
//   - 200 File name with info  Repeated - File information for each item
func HandleGetFileNameList(cc *ClientConn, t *Transaction) (res []Transaction) {
	fullPath, err := ReadPath(
		cc.FileRoot(),
		t.Field(hotline.FieldFilePath).Data,
		nil,
		cc.TextDecoder(),
	)
	if err != nil {
		cc.Logger.Error("error reading file path", "err", err)
		return cc.NewErrReply(t, ErrMsgFileListNotFound)
	}

	fileNames, err := GetFileNameList(cc.ReadFileStore(), fullPath, cc.Server.liveConfig().IgnoreFiles, cc.TextEncoder(), cc.Logger)
	if errors.Is(err, ErrDropBoxAccess) {
		// As in the original servers, a Drop Box looks empty to those who may not see inside, so
		// that they can open it and upload to it without being shown an error.
		return append(res, cc.NewReply(t))
	}
	if err != nil {
		cc.Logger.Error("error getting file name list", "err", err)
		return cc.NewErrReply(t, ErrMsgFileListNotFound)
	}

	res = append(res, cc.NewReply(t, fileNames...))

	return res
}

// =================================
//     Hotline private chat flow
// =================================
// 1. ClientA sends TranInviteNewChat to server with user Type to invite
// 2. Server creates new ChatID
// 3. Server sends TranInviteToChat to invitee
// 4. Server replies to ClientA with new Chat Type
//
// A dialog box pops up in the invitee client with options to accept or decline the invitation.
// If Accepted is clicked:
// 1. ClientB sends TranJoinChat with FieldChatID

// HandleMakeAlias makes a file alias using the specified path.
//
// Access: Make Alias (31)
//
// Fields used in the request:
//   - 201 File name      Required
//   - 202 File path      Required
//   - 212 File new path  Required - Destination path
//
// Fields used in the reply: None
func HandleMakeAlias(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessMakeAlias) {
		return cc.NewErrReply(t, ErrMsgNotAllowedMakeAliases)
	}
	fileName := t.Field(hotline.FieldFileName).Data
	filePath := t.Field(hotline.FieldFilePath).Data
	fileNewPath := t.Field(hotline.FieldFileNewPath).Data

	fullFilePath, err := ReadItemPath(cc.FileRoot(), filePath, fileName, cc.TextDecoder())
	if err != nil {
		cc.Logger.Error("make alias: read source path", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgAliasNotFoundTemplate, string(fileName)))
	}
	defer cc.Server.lockMoves()()
	if err := cc.CheckDropBoxChange(fullFilePath); err != nil {
		return cc.NewErrReply(t, ErrMsgNotAllowedViewDropBoxes)
	}

	if _, err := cc.Server.FS.Stat(fullFilePath); err != nil {
		// As on the original servers, a file whose upload has not finished can have an alias. It
		// leads to the file once the upload is done.
		if _, partialErr := cc.Server.FS.Stat(fullFilePath + IncompleteFileSuffix); !errors.Is(err, os.ErrNotExist) || partialErr != nil {
			cc.Logger.Error("make alias: stat source", "err", err)
			return cc.NewErrReply(t, cc.errText(ErrMsgAliasNotFoundTemplate, string(fileName)))
		}
	}

	fullNewFilePath, err := ReadItemPath(cc.FileRoot(), fileNewPath, fileName, cc.TextDecoder())
	if err != nil {
		cc.Logger.Error("make alias: read destination path", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgAliasFolderNotFoundTemplate, string(fileName)))
	}

	if err := cc.Server.FS.Symlink(fullFilePath, fullNewFilePath); err != nil {
		cc.Logger.Error("make alias: create", "err", err)
		switch {
		case errors.Is(err, os.ErrExist):
			return cc.NewErrReply(t, cc.errText(ErrMsgAliasConflictTemplate, string(fileName)))
		case errors.Is(err, os.ErrNotExist):
			return cc.NewErrReply(t, cc.errText(ErrMsgAliasFolderNotFoundTemplate, string(fileName)))
		default:
			return cc.NewErrReply(t, cc.errText(ErrMsgAliasTemplate, string(fileName), failureReason(err)))
		}
	}

	res = append(res, cc.NewReply(t))
	return res
}
