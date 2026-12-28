package mobius

import (
	"encoding/binary"
	"errors"
	"os"

	"github.com/jhalter/hotline"
)

// HandleDownloadFile downloads a file from the specified path on the server.
//
// Access: Download File (2)
//
// Fields used in the request:
//   - 201 File name              Required
//   - 202 File path              Optional
//   - 203 File resume data       Optional
//   - 204 File transfer options  Optional - Set to 2 for TEXT, JPEG, GIFF, BMP or PICT files
//
// Fields used in the reply:
//   - 108 Transfer size     Size of data to be downloaded
//   - 207 File size         Actual file size
//   - 107 Reference number  Used later for transfer
//   - 116 Waiting count     Queue position
func HandleDownloadFile(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessDownloadFile) {
		return cc.NewErrReply(t, ErrMsgNotAllowedDownloadFiles)
	}

	fileName := t.Field(hotline.FieldFileName).Data
	filePath := t.Field(hotline.FieldFilePath).Data
	resumeData := t.Field(hotline.FieldFileResumeData).Data

	// Optional field for when a client requests file preview
	// Used only for TEXT, JPEG, GIFF, BMP or PICT files
	// The value will always be 2, in one, two or four bytes.
	// Any other value is an ordinary download, as on the original servers.
	var options []byte
	if fieldNumber(t.Field(hotline.FieldFileTransferOptions).Data) == 2 {
		options = []byte{0, 2}
	}

	// As on the original servers, a preview is sent whole: resume data that comes with it is
	// not looked at.
	var resume *hotline.FileResumeData
	if resumeData != nil && options == nil {
		resume = &hotline.FileResumeData{}
		if err := resume.UnmarshalBinary(resumeData); err != nil {
			cc.Logger.Error("download file: unmarshal resume data", "err", err)
			return cc.NewErrReply(t, ErrMsgFileResumeData)
		}
	}

	fullFilePath, err := ReadItemPath(cc.FileRoot(), filePath, fileName, cc.TextDecoder())
	if err != nil {
		cc.Logger.Error("download file: read path", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgDownloadNotFoundTemplate, string(fileName)))
	}

	hlFile, err := newDownloadFile(cc.ReadFileStore(), fullFilePath, resume, cc.TextEncoder())
	if errors.Is(err, ErrDropBoxAccess) {
		return cc.NewErrReply(t, cc.errText(ErrMsgDownloadDropBoxTemplate, string(fileName)))
	}
	if errors.Is(err, ErrResumeOffset) {
		cc.Logger.Error("download file: resume", "err", err)
		return cc.NewErrReply(t, ErrMsgFileResumeData)
	}
	if err != nil {
		cc.Logger.Error("download file: open file", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgDownloadNotFoundTemplate, string(fileName)))
	}

	// Both fork headers already give the remaining sizes.
	xferSize, err := hlFile.Ffo.TransferSize()
	if err != nil {
		cc.Logger.Error("download file: transfer size", "err", err)
		return cc.NewErrReply(t, ErrMsgDownloadFile)
	}

	if options != nil {
		// A preview sends the data fork alone.
		xferSize = hlFile.Ffo.DataHeader.DataSize

		// As on the original servers, there is no transfer when there is nothing to send: the
		// reply has the size alone, and no reference number.
		if xferSize == 0 {
			return append(res, cc.NewReply(t, hotline.NewField(hotline.FieldTransferSize, beNum(0))))
		}
	}

	// Configure the transfer before it is registered: its reference number is claimable as soon
	// as it is, and a failure after that would leave an unused entry behind.
	ft := cc.NewFileTransfer(
		FileDownload,
		cc.FileRoot(),
		fileName,
		filePath,
		be32(xferSize),
		func(ft *FileTransfer) {
			ft.FileResumeData = resume
			ft.Options = options
		},
	)

	waiting, err := cc.QueueDownload(ft)
	if err != nil {
		return queueErrReply(cc, t, err)
	}

	// The fields are in the order of Hotline Server 1.9.1, the sizes in two bytes when they fit.
	res = append(res, cc.NewReply(t,
		hotline.NewField(hotline.FieldTransferSize, beNum(xferSize)),
		hotline.NewField(hotline.FieldFileSize, beNum(wholeFileSize(hlFile))),
		hotline.NewField(hotline.FieldRefNum, ft.RefNum[:]),
		NewWaitingCountField(waiting),
	))

	return res
}

// HandleDownloadFolder downloads all files from the specified folder and its subfolders.
//
// Access: Download Folder (39)
//
// Fields used in the request:
//   - 201 File name  Required
//   - 202 File path  Optional
//
// Fields used in the reply:
//   - 220 Folder item count  Number of items in the folder
//   - 107 Reference number   Used later for transfer
//   - 108 Transfer size      Size of data to be downloaded
//   - 116 Waiting count      Queue position
func HandleDownloadFolder(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessDownloadFolder) {
		return cc.NewErrReply(t, ErrMsgNotAllowedDownloadFolders)
	}

	folderName := string(t.Field(hotline.FieldFileName).Data)
	fullFilePath, err := ReadPath(cc.FileRoot(), t.Field(hotline.FieldFilePath).Data, t.Field(hotline.FieldFileName).Data, cc.TextDecoder())
	if err != nil {
		cc.Logger.Error("download folder: read path", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgDownloadFldrNotFoundTemplate, folderName))
	}

	store := cc.ReadFileStore()
	if info, err := store.Stat(fullFilePath); err == nil && !info.IsDir() {
		return cc.NewErrReply(t, cc.errText(ErrMsgDownloadFldrNotFoundTemplate, folderName))
	}
	transferSize, err := CalcTotalSize(store, fullFilePath)
	if errors.Is(err, ErrDropBoxAccess) {
		// The original servers write the folder's name in small letters here.
		return cc.NewErrReply(t, cc.errText(ErrMsgDownloadFldrDropBoxTemplate, asciiLower(folderName)))
	}
	if errors.Is(err, os.ErrNotExist) {
		return cc.NewErrReply(t, cc.errText(ErrMsgDownloadFldrNotFoundTemplate, folderName))
	}
	if err != nil {
		cc.Logger.Error("download folder: calc total size", "err", err)
		return cc.NewErrReply(t, ErrMsgDownloadFolder)
	}
	itemCount, err := CalcItemCount(store, fullFilePath)
	if err != nil {
		cc.Logger.Error("download folder: calc item count", "err", err)
		return cc.NewErrReply(t, ErrMsgDownloadFolder)
	}

	// As on the original servers, there is no transfer for a folder with nothing in it: the reply
	// has no reference number.
	if fieldNumber(itemCount) == 0 {
		return append(res, cc.NewReply(t,
			hotline.NewField(hotline.FieldTransferSize, beNum(fieldNumber(transferSize))),
			hotline.NewField(hotline.FieldFolderItemCount, itemCount),
		))
	}

	fileTransfer := cc.NewFileTransfer(FolderDownload, cc.FileRoot(), t.Field(hotline.FieldFileName).Data, t.Field(hotline.FieldFilePath).Data, transferSize)

	waiting, err := cc.QueueDownload(fileTransfer)
	if err != nil {
		return queueErrReply(cc, t, err)
	}

	res = append(res, cc.NewReply(t,
		hotline.NewField(hotline.FieldTransferSize, beNum(fieldNumber(transferSize))),
		hotline.NewField(hotline.FieldFolderItemCount, itemCount),
		hotline.NewField(hotline.FieldRefNum, fileTransfer.RefNum[:]),
		NewWaitingCountField(waiting),
	))
	return res
}

// queueErrReply answers a download request that the queue turned away. A session that has
// ended gets no reply.
func queueErrReply(cc *ClientConn, t *Transaction, err error) []Transaction {
	if errors.Is(err, ErrDownloadQueueFull) {
		return cc.NewErrReply(t, ErrMsgDownloadQueueFull)
	}
	return nil
}

// uploadFolderExists reports whether the folder that an upload is for is there. The file root always
// is. A file of that name is no folder: the original servers answer that the folder could not be
// found. An error other than its absence is left for the transfer to run into.
func (cc *ClientConn) uploadFolderExists(fp hotline.FilePath, filePath []byte) bool {
	if len(fp) == 0 {
		return true
	}
	folder, err := ReadPath(cc.FileRoot(), filePath, nil, cc.TextDecoder())
	if err != nil {
		return false
	}
	info, err := cc.Server.FS.Stat(folder)
	if err == nil {
		return info.IsDir()
	}
	return !errors.Is(err, os.ErrNotExist)
}

// HandleUploadFolder uploads all files from a local folder and its subfolders to the server.
//
// Access: Upload File (1)
//
// Fields used in the request:
//   - 201 File name              Required
//   - 202 File path              Optional
//   - 108 Transfer size          Total size of all items in the folder
//   - 220 Folder item count      Number of items in the folder
//   - 204 File transfer options  Optional - Currently set to 1
//
// Fields used in the reply:
//   - 107 Reference number  Used later for transfer
func HandleUploadFolder(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessUploadFolder) {
		return cc.NewErrReply(t, ErrMsgNotAllowedUploadFolders)
	}

	folderName := string(t.Field(hotline.FieldFileName).Data)

	var fp hotline.FilePath
	if t.Field(hotline.FieldFilePath).Data != nil {
		if err := fp.UnmarshalBinary(t.Field(hotline.FieldFilePath).Data); err != nil {
			cc.Logger.Error("upload folder: parse file path", "err", err)
			return cc.NewErrReply(t, cc.errText(ErrMsgUploadFolderNotFoundTemplate, "folder", folderName))
		}
	}

	// As in the original server, an empty name counts as one that is taken.
	if folderName == "" {
		return cc.NewErrReply(t, cc.errText(ErrMsgFolderUploadConflictTemplate, ""))
	}

	// Validate the destination now, so the upload-folder check below sees the folder the
	// transfer will actually write to.
	fullFolderPath, err := ReadItemPath(cc.FileRoot(), t.Field(hotline.FieldFilePath).Data, t.Field(hotline.FieldFileName).Data, cc.TextDecoder())
	if err != nil {
		cc.Logger.Error("upload folder: read path", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgUploadTemplate, folderName, failureReason(err)))
	}

	// Handle special cases for Upload and Drop Box folders
	if !cc.Authorize(hotline.AccessUploadAnywhere) {
		if !IsUploadDir(fp) && !IsDropBoxPath(fp) {
			return cc.NewErrReply(t, cc.errText(ErrMsgUploadRestrictedTemplate, "folder", folderName))
		}
	}
	if !cc.uploadFolderExists(fp, t.Field(hotline.FieldFilePath).Data) {
		return cc.NewErrReply(t, cc.errText(ErrMsgUploadFolderNotFoundTemplate, "folder", folderName))
	}

	// As in Hotline Server 1.9.1, a folder is added to only when the client asks to resume it
	// (option 1), and can be resumed only if it is there. The option is a number of one, two or
	// four bytes, as it is for a file upload.
	resume := fieldNumber(t.Field(hotline.FieldFileTransferOptions).Data) == 1
	existing, statErr := cc.Server.FS.Stat(fullFolderPath)
	switch {
	case statErr == nil && !resume:
		return cc.NewErrReply(t, cc.errText(ErrMsgFolderUploadConflictTemplate, folderName))
	case resume && (statErr != nil || !existing.IsDir()):
		// A file of that name is not a folder to add to.
		return cc.NewErrReply(t, cc.errText(ErrMsgResumeFolderMissingTemplate, folderName))
	}

	// As on Hotline Server 1.9.1, a folder upload that announces no items, or leaves the count
	// out, makes the folder and is done: the reply has no reference number. The transfer size
	// may be left out.
	// A field that is there has to be a number, though.
	countField := t.Field(hotline.FieldFolderItemCount).Data
	if countField != nil && len(countField) != 1 && len(countField) != 2 && len(countField) != 4 {
		return cc.NewErrReply(t, ErrMsgUploadFolder)
	}
	if t.Field(hotline.FieldTransferSize).Data != nil {
		if _, err := t.Field(hotline.FieldTransferSize).DecodeUint32(); err != nil {
			return cc.NewErrReply(t, ErrMsgUploadFolder)
		}
	}
	itemCount := int(fieldNumber(countField))
	if itemCount == 0 {
		if statErr != nil {
			if err := cc.Server.FS.Mkdir(fullFolderPath, 0777); err != nil {
				cc.Logger.Error("upload folder: make folder", "err", err)
				return cc.NewErrReply(t, cc.errText(ErrMsgUploadTemplate, folderName, failureReason(err)))
			}
		}
		return append(res, cc.NewReply(t))
	}

	fileTransfer := cc.NewFolderUploadTransfer(
		cc.FileRoot(),
		t.Field(hotline.FieldFileName).Data,
		t.Field(hotline.FieldFilePath).Data,
		t.Field(hotline.FieldTransferSize).Data,
		itemCount,
	)

	return append(res, cc.NewReply(t, hotline.NewField(hotline.FieldRefNum, fileTransfer.RefNum[:])))
}

// HandleUploadFile uploads a file to the specified path on the server.
//
// Access: Upload File (1)
//
// Fields used in the request:
//   - 201 File name              Required
//   - 202 File path              Optional
//   - 204 File transfer options  Optional - Used to resume download, value 2
//   - 108 File transfer size     Optional - Used if download is not resumed
//
// Fields used in the reply:
//   - 203 File resume data  Optional - Used only to resume download
//   - 107 Reference number  Transfer reference
func HandleUploadFile(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessUploadFile) {
		return cc.NewErrReply(t, ErrMsgNotAllowedUploadFiles)
	}

	fileName := t.Field(hotline.FieldFileName).Data
	filePath := t.Field(hotline.FieldFilePath).Data
	// As on Hotline Server 1.9.1, only option 1 asks to resume an upload. With any other value
	// the request is an ordinary upload.
	transferOptions := t.Field(hotline.FieldFileTransferOptions).Data
	if fieldNumber(transferOptions) != 1 {
		transferOptions = nil
	}
	// Resume requests may omit the total size; the resume offset is not a substitute.
	transferSize := t.Field(hotline.FieldTransferSize).Data
	if transferSize != nil {
		if _, err := t.Field(hotline.FieldTransferSize).DecodeUint32(); err != nil {
			return cc.NewErrReply(t, ErrMsgUploadFile)
		}
	}

	var fp hotline.FilePath
	if filePath != nil {
		if err := fp.UnmarshalBinary(filePath); err != nil {
			cc.Logger.Error("upload file: parse file path", "err", err)
			return cc.NewErrReply(t, cc.errText(ErrMsgUploadFolderNotFoundTemplate, "file", string(fileName)))
		}
	}

	// Handle special cases for Upload and Drop Box folders
	if !cc.Authorize(hotline.AccessUploadAnywhere) {
		if !IsUploadDir(fp) && !IsDropBoxPath(fp) {
			return cc.NewErrReply(t, cc.errText(ErrMsgUploadRestrictedTemplate, "file", string(fileName)))
		}
	}
	// As in the original server, an empty name counts as one that is taken.
	if len(fileName) == 0 {
		return cc.NewErrReply(t, cc.errText(ErrMsgFileUploadConflictTemplate, ""))
	}
	fullFilePath, err := ReadItemPath(cc.FileRoot(), filePath, fileName, cc.TextDecoder())
	if err != nil {
		cc.Logger.Error("upload file: read path", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgUploadTemplate, string(fileName), failureReason(err)))
	}
	if !cc.uploadFolderExists(fp, filePath) {
		return cc.NewErrReply(t, cc.errText(ErrMsgUploadFolderNotFoundTemplate, "file", string(fileName)))
	}

	if existing, err := cc.Server.FS.Stat(fullFilePath); err == nil {
		if transferOptions != nil {
			if existing.IsDir() {
				// A folder of that name is no upload of a file to go on with.
				return cc.NewErrReply(t, cc.errText(ErrMsgResumeFileMissingTemplate, string(fileName)))
			}
			return cc.NewErrReply(t, cc.errText(ErrMsgResumeUploadCompleteTemplate, string(fileName)))
		}
		return cc.NewErrReply(t, cc.errText(ErrMsgFileUploadConflictTemplate, string(fileName)))
	}

	var resumeField []hotline.Field
	var resume *hotline.FileResumeData

	// client has requested to resume a partially transferred file
	if transferOptions != nil {
		// If there is no partial file to resume from, fall back to a normal upload
		// reply (with the reference number already set) rather than discarding it.
		if fileInfo, err := cc.Server.FS.Stat(fullFilePath + IncompleteFileSuffix); err != nil {
			cc.Logger.Info("upload file: no partial file to resume, starting fresh upload", "err", err)
		} else {
			resume = uploadResumeData(cc.Server.FS, fullFilePath, fileInfo.Size(), cc.Server.Config.PreserveResourceForks)
			b, err := resume.MarshalBinary()
			if err != nil {
				cc.Logger.Error("upload file: encode resume data", "err", err)
				return cc.NewErrReply(t, ErrMsgFileResumeData)
			}

			resumeField = append(resumeField, hotline.NewField(hotline.FieldFileResumeData, b))
		}
	} else if fileInfo, err := cc.Server.FS.Stat(fullFilePath + IncompleteFileSuffix); err == nil && fileInfo.Size() > 0 {
		// A whole file sent after an interrupted upload would be added to the end of the part that
		// is already here. As in the original servers, the partial file counts as an existing one:
		// the client must resume it, or have it deleted first.
		return cc.NewErrReply(t, cc.errText(ErrMsgFileUploadConflictTemplate, string(fileName)))
	}

	ft := cc.NewFileTransfer(FileUpload, cc.FileRoot(), fileName, filePath, transferSize, func(ft *FileTransfer) {
		ft.FileResumeData = resume
	})

	// Hotline Server 1.9.1 sends the resume data before the reference number.
	reply := cc.NewReply(t, append(resumeField, hotline.NewField(hotline.FieldRefNum, ft.RefNum[:]))...)

	return append(res, reply)
}

// HandleCancelDownload cancels one of the sender's own file or folder downloads, whether it is
// waiting in the download queue, waiting for its transfer connection, or being sent. As in
// Hotline Server 1.9.1, a reference number that names none of them is ignored, and the reply is
// the same either way.
//
// Fields used in the request:
//   - 107 Reference number  From the reply to the download request
//
// Fields used in the reply: None
func HandleCancelDownload(cc *ClientConn, t *Transaction) (res []Transaction) {
	if ref := t.Field(hotline.FieldRefNum).Data; len(ref) == len(FileTransferID{}) {
		cc.CancelDownload(FileTransferID(ref))
	}
	return append(res, cc.NewReply(t))
}

// HandleDownloadBanner requests a new banner from the server.
//
// Fields used in the request: None
//
// Fields used in the reply:
//   - 107 Reference number  Used later for transfer
//   - 108 Transfer size     Size of data to be downloaded
func HandleDownloadBanner(cc *ClientConn, t *Transaction) (res []Transaction) {
	ft := cc.NewFileTransfer(BannerDownload, "", nil, nil, nil)

	// The size first and in two bytes when it fits, as Hotline Server 1.9.1 writes it.
	return append(res, cc.NewReply(t,
		hotline.NewField(hotline.FieldTransferSize, beNum(binary.BigEndian.Uint32(ft.TransferSize))),
		hotline.NewField(hotline.FieldRefNum, ft.RefNum[:]),
	))
}

// wholeFileSize is the size of both forks together. Hotline Server 1.9.1 sends it as the file size
// of every download, whether resumed, previewed or neither.
func wholeFileSize(f *File) uint32 {
	size := int64(f.Ffo.DataHeader.DataSize) + f.dataOffset + int64(f.Ffo.ResourceHeader.DataSize) + f.rsrcOffset
	return clamp32(size)
}

// uploadResumeData tells a client where to go on with an upload whose partial data fork is
// dataSize bytes: as Hotline Server 1.9.1 does, for both forks, each with the bytes that are here,
// so that the client sends only the rest of the resource fork too. A store that cannot add to a
// resource fork has the client send all of it.
func uploadResumeData(store FileStore, fullPath string, dataSize int64, preserveForks bool) *hotline.FileResumeData {
	var rsrcSize int64
	if _, rewrites := store.(forkRewriter); preserveForks && !rewrites {
		if f, err := NewFile(store, fullPath, 0); err == nil {
			rsrcSize = f.rsrcForkSize()
		}
	}
	return &hotline.FileResumeData{
		Forks: []hotline.ForkOffset{
			{Fork: hotline.ForkTypeDATA, Offset: clamp32(dataSize)},
			{Fork: hotline.ForkTypeMACR, Offset: clamp32(rsrcSize)},
		},
	}
}

// asciiLower returns s with its capital letters A to Z made small. Other bytes, which are in the
// client's text encoding, stay as they are.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
