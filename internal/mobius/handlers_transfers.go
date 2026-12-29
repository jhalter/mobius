package mobius

import (
	"encoding/binary"
	"errors"
	"math"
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
	// Original servers recognize 2. In negotiated mode any nonzero value
	// asks for raw data, including when the preview has an offset.
	var options []byte
	if opt := fieldNumber(t.Field(hotline.FieldFileTransferOptions).Data); opt == 2 || (cc.largeFiles && opt != 0) {
		options = []byte{0, 2}
	}

	// Classic previews ignore resume data. Negotiated previews can resume
	// from the client's data fork offset.
	var resume *hotline.FileResumeData
	if resumeData != nil && (options == nil || cc.largeFiles) {
		resume = &hotline.FileResumeData{}
		if err := resume.UnmarshalBinary(resumeData); err != nil {
			cc.Logger.Error("download file: unmarshal resume data", "err", err)
			return cc.NewErrReply(t, ErrMsgFileResumeData)
		}
	}

	// Only a negotiated companion overrides the clamped DATA offset in RFLT.
	var offset *int64
	if b := t.Field(hotline.FieldOffset64).Data; b != nil {
		if !cc.largeFiles || len(b) != 8 || binary.BigEndian.Uint64(b) > math.MaxInt64 || resume == nil {
			return cc.NewErrReply(t, ErrMsgFileResumeData)
		}
		n := int64(binary.BigEndian.Uint64(b))
		offset = &n
	}

	fullFilePath, err := ReadItemPath(cc.FileRoot(), filePath, fileName, cc.TextDecoder())
	if err != nil {
		cc.Logger.Error("download file: read path", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgDownloadNotFoundTemplate, string(fileName)))
	}

	hlFile, err := openDownload(cc.ReadFileStore(), fullFilePath, resume, offset, cc.TextEncoder())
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

	xferSize, err := hlFile.downloadSize(cc.largeFiles, options != nil)
	if err != nil {
		cc.Logger.Error("download file: transfer size", "err", err)
		return cc.NewErrReply(t, ErrMsgDownloadFile)
	}

	fields := []hotline.Field{hotline.NewField(hotline.FieldTransferSize, beNum(uint32(min(xferSize, math.MaxUint32))))}
	if options != nil && xferSize == 0 && !cc.largeFiles {
		return append(res, cc.NewReply(t, fields...))
	}
	size := hlFile.wholeSize()
	fields = append(fields, hotline.NewField(hotline.FieldFileSize, beNum(uint32(min(size, math.MaxUint32)))))
	if cc.largeFiles {
		fields = append(fields, hotline.NewSizeField(hotline.FieldTransferSize64, xferSize),
			hotline.NewSizeField(hotline.FieldFileSize64, size),
			hotline.NewSizeField(hotline.FieldOffset64, uint64(hlFile.dataOffset)))
	}

	// Configure the transfer before it is registered: its reference number is claimable as soon
	// as it is, and a failure after that would leave an unused entry behind.
	ft := cc.NewFileTransfer(
		FileDownload,
		cc.FileRoot(),
		fileName,
		filePath,
		transferLength(xferSize),
		func(ft *FileTransfer) {
			ft.FileResumeData = resume
			ft.offset64 = offset
			ft.Options = options
		},
	)

	waiting, err := cc.QueueDownload(ft)
	if err != nil {
		return queueErrReply(cc, t, err)
	}

	fields = append(fields, hotline.NewField(hotline.FieldRefNum, ft.RefNum[:]), NewWaitingCountField(waiting))
	return append(res, cc.NewReply(t, fields...))
}

// transferLength retains the exact size through the queue and the transfer.
func transferLength(size uint64) []byte {
	if size > math.MaxUint32 {
		return binary.BigEndian.AppendUint64(nil, size)
	}
	return be32(uint32(size))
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
	transferSize, itemCount, err := folderTotals(store, fullFilePath, cc.largeFiles)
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
	if !cc.largeFiles && itemCount > math.MaxUint16 {
		return cc.NewErrReply(t, ErrMsgDownloadFolder)
	}
	fields := []hotline.Field{
		hotline.NewField(hotline.FieldTransferSize, beNum(uint32(min(transferSize, math.MaxUint32)))),
		hotline.NewField(hotline.FieldFolderItemCount, binary.BigEndian.AppendUint16(nil, uint16(min(itemCount, math.MaxUint16)))),
	}
	if cc.largeFiles {
		fields = append(fields,
			hotline.NewSizeField(hotline.FieldTransferSize64, transferSize),
			hotline.NewSizeField(hotline.FieldFolderItemCount64, itemCount),
		)
	}
	// The original servers issue no reference for an empty folder.
	if itemCount != 0 || cc.largeFiles {
		ft := cc.NewFileTransfer(FolderDownload, cc.FileRoot(), t.Field(hotline.FieldFileName).Data, t.Field(hotline.FieldFilePath).Data, transferLength(transferSize))
		waiting, err := cc.QueueDownload(ft)
		if err != nil {
			return queueErrReply(cc, t, err)
		}
		fields = append(fields, hotline.NewField(hotline.FieldRefNum, ft.RefNum[:]), NewWaitingCountField(waiting))
	}
	return append(res, cc.NewReply(t, fields...))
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
	// may be left out, and as on that server it is accepted whatever the size of its field: one
	// that is no number of one, two or four bytes leaves the size unknown.
	// An item count that is there has to be a number, though.
	countField := t.Field(hotline.FieldFolderItemCount).Data
	if countField != nil && len(countField) != 1 && len(countField) != 2 && len(countField) != 4 {
		return cc.NewErrReply(t, ErrMsgUploadFolder)
	}
	count := uint64(fieldNumber(countField))
	if data := t.Field(hotline.FieldFolderItemCount64).Data; data != nil {
		if !cc.largeFiles || len(data) != 8 {
			return cc.NewErrReply(t, ErrMsgUploadFolder)
		}
		count = binary.BigEndian.Uint64(data)
	}
	size, ok := uploadTransferSize(cc, t)
	if !ok || count > math.MaxInt {
		return cc.NewErrReply(t, ErrMsgUploadFolder)
	}
	itemCount := int(count)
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
		size,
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
	// Classic peers use 1. In negotiated mode accept any nonzero
	// request for a resume quote, as the extension recommends.
	opt := fieldNumber(t.Field(hotline.FieldFileTransferOptions).Data)
	requestResume := opt == 1 || (cc.largeFiles && opt != 0)
	// Resume requests may omit the total size; the resume offset is not a substitute. As on
	// Hotline Server 1.9.1, the upload is accepted whatever the size of the field: one that is no
	// number of one, two or four bytes leaves the size unknown.
	transferSize, ok := uploadTransferSize(cc, t)
	if !ok {
		return cc.NewErrReply(t, ErrMsgUploadFile)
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
		if requestResume {
			if existing.IsDir() {
				// A folder of that name is no upload of a file to go on with.
				return cc.NewErrReply(t, cc.errText(ErrMsgResumeFileMissingTemplate, string(fileName)))
			}
			return cc.NewErrReply(t, cc.errText(ErrMsgResumeUploadCompleteTemplate, string(fileName)))
		}
		return cc.NewErrReply(t, cc.errText(ErrMsgFileUploadConflictTemplate, string(fileName)))
	}

	var resumeField []hotline.Field
	var offset *int64
	var digest *hotline.PartialDigest
	var resume *hotline.FileResumeData

	// client has requested to resume a partially transferred file
	if requestResume {
		// If there is no partial file to resume from, fall back to a normal upload
		// reply (with the reference number already set) rather than discarding it.
		if fileInfo, err := cc.Server.FS.Stat(fullFilePath + IncompleteFileSuffix); err != nil {
			cc.Logger.Info("upload file: no partial file to resume, starting fresh upload", "err", err)
		} else {
			resume = uploadResumeData(cc.Server.FS, fullFilePath, fileInfo.Size(), !cc.largeFiles && cc.Server.Config.PreserveResourceForks)
			if cc.largeFiles {
				n := fileInfo.Size()
				offset = &n
				resumeField = append(resumeField, hotline.NewSizeField(hotline.FieldOffset64, uint64(n)))
				if d, err := partialDigest(cc.Server.FS, fullFilePath, n); err == nil {
					digest = &d
					resumeField = append(resumeField, hotline.NewField(hotline.FieldPartialDigest, d[:]))
				}
			}
			b, err := resume.MarshalBinary()
			if err != nil {
				cc.Logger.Error("upload file: encode resume data", "err", err)
				return cc.NewErrReply(t, ErrMsgFileResumeData)
			}

			resumeField = append(resumeField, hotline.NewField(hotline.FieldFileResumeData, b))
		}
	} else if fileInfo, err := cc.Server.FS.Stat(fullFilePath + IncompleteFileSuffix); !cc.largeFiles && err == nil && fileInfo.Size() > 0 {
		// A whole file sent after an interrupted upload would be added to the end of the part that
		// is already here. As in the original servers, the partial file counts as an existing one:
		// the client must resume it, or have it deleted first.
		return cc.NewErrReply(t, cc.errText(ErrMsgFileUploadConflictTemplate, string(fileName)))
	}

	ft := cc.NewFileTransfer(FileUpload, cc.FileRoot(), fileName, filePath, transferSize, func(ft *FileTransfer) {
		ft.FileResumeData = resume
		ft.offset64, ft.partialDigest = offset, digest
	})
	if cc.largeFiles {
		if n, err := ft.length(); err == nil {
			resumeField = append(resumeField, hotline.NewField(hotline.FieldTransferSize, be32(uint32(min(n, math.MaxUint32)))), hotline.NewSizeField(hotline.FieldTransferSize64, n))
		}
	}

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

// uploadResumeData tells a client where to go on with an upload whose partial data fork is
// dataSize bytes: as Hotline Server 1.9.1 does, for both forks, each with the bytes that are here,
// so that the client sends only the rest of the resource fork too. A store that cannot add to a
// resource fork has the client send all of it.
func uploadResumeData(store FileStore, fullPath string, dataSize int64, preserveForks bool) *hotline.FileResumeData {
	var rsrcSize int64
	if _, rewrites := store.(forkRewriter); preserveForks && !rewrites {
		if f, err := NewFile(store, fullPath, 0); err == nil {
			rsrcSize = f.rsrcForkSize()
			// RFLT has no companion offset for MACR. A clamped offset
			// would cause the sender to repeat bytes from a large fork.
			if rsrcSize > math.MaxUint32 {
				rsrcSize = 0
			}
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
