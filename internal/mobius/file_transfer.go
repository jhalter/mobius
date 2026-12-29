package mobius

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jhalter/hotline"
	"golang.org/x/text/encoding"
)

type FileTransferID [4]byte

var (
	// ErrTransferUnknown is returned by Claim for a reference number that was never issued, has
	// already been claimed, or belonged to a session that has ended.
	ErrTransferUnknown = errors.New("unknown or already used transfer reference")

	// ErrTransferOwnerGone is returned when the session that requested a transfer is no longer
	// connected.
	ErrTransferOwnerGone = errors.New("transfer requested by a session that has ended")

	// ErrTransferExpired is returned by Claim for a reference number that went unused for longer
	// than the pending transfer lifetime.
	ErrTransferExpired = errors.New("transfer reference expired")

	// ErrTransferCancelled is returned for a download that its client cancelled.
	ErrTransferCancelled = errors.New("download cancelled by the client")

	// ErrTransferSessionEnded is returned for a transfer that was running when the session that
	// requested it ended.
	ErrTransferSessionEnded = errors.New("transfer ended with the session that requested it")
)

const (
	// defaultPendingTransferTTL bounds how long a reference number stays valid before a client
	// connects with it. Clients connect as soon as the server replies, so this only removes
	// transfers that are never going to be used. A transfer in progress is not timed.
	defaultPendingTransferTTL = 5 * time.Minute

	// pendingTransferSweepInterval is the minimum time between sweeps of expired transfers.
	pendingTransferSweepInterval = time.Minute
)

// FileTransferMgr tracks transfers between the request that issues a reference number and the
// transfer connection that presents it.
type FileTransferMgr interface {
	// Add assigns ft a reference number and registers it as pending.
	Add(ft *FileTransfer)
	// Claim removes and returns a pending transfer. Each reference number can be claimed at most
	// once, so concurrent connections presenting the same number get the transfer only once.
	Claim(id FileTransferID) (*FileTransfer, error)
	// Done removes a claimed transfer from its owner's transfer list once it has finished.
	Done(ft *FileTransfer)
	// RemovePending drops every unclaimed transfer issued to cc. It is called when the session
	// ends, so a disconnected, kicked or banned user's reference numbers stop working. Transfers
	// already in progress are not affected.
	RemovePending(cc *ClientConn)
	// Renew restarts the lifetime of a pending transfer. The download queue calls it when a
	// queued download gets its slot, so a client that waits for its turn before connecting
	// still finds its reference number valid. It does nothing once the transfer is claimed.
	Renew(id FileTransferID)
	// Withdraw removes ft if it is still pending, and reports whether it did. Unlike Claim, it
	// never touches another transfer that has since been issued the same reference number.
	Withdraw(ft *FileTransfer) bool
}

// pendingTransfer is an issued transfer that no connection has claimed yet.
type pendingTransfer struct {
	ft      *FileTransfer
	expires time.Time
}

type MemFileTransferMgr struct {
	fileTransfers map[FileTransferID]pendingTransfer
	lastSweep     time.Time

	// ttl is how long a reference number stays valid. Zero selects the default; tests shorten it.
	ttl time.Duration
	// now and readRand default to time.Now and crypto/rand when nil; tests replace them.
	now      func() time.Time
	readRand func([]byte)

	mu sync.Mutex
}

func NewMemFileTransferMgr() *MemFileTransferMgr {
	return &MemFileTransferMgr{
		fileTransfers: make(map[FileTransferID]pendingTransfer),
	}
}

func (ftm *MemFileTransferMgr) clock() time.Time {
	if ftm.now != nil {
		return ftm.now()
	}
	return time.Now()
}

func (ftm *MemFileTransferMgr) ttlOrDefault() time.Duration {
	if ftm.ttl > 0 {
		return ftm.ttl
	}
	return defaultPendingTransferTTL
}

// expired reports whether p has outlived its lifetime. A download still waiting in the queue
// never expires: its lifetime starts again when it gets a slot. The caller holds ftm.mu.
func (p pendingTransfer) expired(now time.Time) bool {
	return !now.Before(p.expires) && !p.ft.waitingForSlot()
}

// sweepExpired removes expired pending transfers, at most once per sweep interval, and returns
// them so the caller can release their download slots once it has dropped ftm.mu. It runs from
// Add, the only way the pending map grows, so expired entries cannot accumulate without a
// background goroutine. The caller holds ftm.mu.
func (ftm *MemFileTransferMgr) sweepExpired(now time.Time) []*FileTransfer {
	if now.Sub(ftm.lastSweep) < pendingTransferSweepInterval {
		return nil
	}
	ftm.lastSweep = now
	var dropped []*FileTransfer
	for id, p := range ftm.fileTransfers {
		if p.expired(now) {
			delete(ftm.fileTransfers, id)
			p.ft.ClientConn.ClientFileTransferMgr.Delete(p.ft.Type, id)
			dropped = append(dropped, p.ft)
		}
	}
	return dropped
}

// releaseDownloads frees the download slots of pending transfers that were dropped unused.
// The caller must not hold ftm.mu: releasing a slot can start another download, which renews
// that download's reference number.
func releaseDownloads(fts []*FileTransfer) {
	for _, ft := range fts {
		if ft.queue != nil {
			ft.ClientConn.Server.downloadQueue().Release(ft)
		}
	}
}

func (ftm *MemFileTransferMgr) Add(ft *FileTransfer) {
	releaseDownloads(ftm.add(ft))
}

// add registers ft and returns the expired transfers it swept.
func (ftm *MemFileTransferMgr) add(ft *FileTransfer) []*FileTransfer {
	ftm.mu.Lock()
	defer ftm.mu.Unlock()

	now := ftm.clock()
	dropped := ftm.sweepExpired(now)

	readRand := ftm.readRand
	if readRand == nil {
		readRand = func(b []byte) { _, _ = rand.Read(b) }
	}
	// Never replace another pending transfer: draw again until the number is free.
	for {
		readRand(ft.RefNum[:])
		if _, taken := ftm.fileTransfers[ft.RefNum]; !taken {
			break
		}
	}

	ftm.fileTransfers[ft.RefNum] = pendingTransfer{ft: ft, expires: now.Add(ftm.ttlOrDefault())}

	ft.ClientConn.ClientFileTransferMgr.Add(ft.Type, ft)

	return dropped
}

func (ftm *MemFileTransferMgr) Claim(id FileTransferID) (*FileTransfer, error) {
	ftm.mu.Lock()

	p, ok := ftm.fileTransfers[id]
	if !ok {
		ftm.mu.Unlock()
		return nil, ErrTransferUnknown
	}
	delete(ftm.fileTransfers, id)

	// Checked here as well as in the sweep, so expiry takes effect exactly at the deadline.
	if p.expired(ftm.clock()) {
		p.ft.ClientConn.ClientFileTransferMgr.Delete(p.ft.Type, id)
		ftm.mu.Unlock()
		releaseDownloads([]*FileTransfer{p.ft})
		return nil, ErrTransferExpired
	}

	ftm.mu.Unlock()
	return p.ft, nil
}

func (ftm *MemFileTransferMgr) Withdraw(ft *FileTransfer) bool {
	ftm.mu.Lock()
	defer ftm.mu.Unlock()

	if p, ok := ftm.fileTransfers[ft.RefNum]; ok && p.ft == ft {
		delete(ftm.fileTransfers, ft.RefNum)
		ft.ClientConn.ClientFileTransferMgr.Delete(ft.Type, ft.RefNum)
		return true
	}
	return false
}

func (ftm *MemFileTransferMgr) Renew(id FileTransferID) {
	ftm.mu.Lock()
	defer ftm.mu.Unlock()

	if p, ok := ftm.fileTransfers[id]; ok {
		p.expires = ftm.clock().Add(ftm.ttlOrDefault())
		ftm.fileTransfers[id] = p
	}
}

func (ftm *MemFileTransferMgr) Done(ft *FileTransfer) {
	ft.ClientConn.ClientFileTransferMgr.Delete(ft.Type, ft.RefNum)
}

func (ftm *MemFileTransferMgr) RemovePending(cc *ClientConn) {
	ftm.mu.Lock()
	var dropped []*FileTransfer
	for id, p := range ftm.fileTransfers {
		if p.ft.ClientConn == cc {
			delete(ftm.fileTransfers, id)
			cc.ClientFileTransferMgr.Delete(p.ft.Type, id)
			dropped = append(dropped, p.ft)
		}
	}
	ftm.mu.Unlock()

	releaseDownloads(dropped)
}

// FileTransferType says what a transfer on the file transfer port is for. It is the server's own
// record: the values are not sent on the wire.
type FileTransferType uint8

// File transfer types.
const (
	FileDownload FileTransferType = iota
	FileUpload
	FolderDownload
	FolderUpload
	BannerDownload
)

type FileTransfer struct {
	FileRoot         string
	FileName         []byte
	FilePath         []byte
	RefNum           [4]byte
	Type             FileTransferType
	TransferSize     []byte
	FolderItemCount  int
	FileResumeData   *hotline.FileResumeData
	offset64         *int64
	largeFiles       bool
	partialDigest    *hotline.PartialDigest // quoted with offset64 on an upload resume
	upload           uploadHeader           // private to the claimed transfer connection
	Options          []byte
	bytesSentCounter *WriteCounter
	ClientConn       *ClientConn
	bannerData       []byte // immutable payload captured before this transfer is registered

	// queue is the download's place in the download queue, shared by copies of the transfer. It
	// is nil for transfers that are not limited.
	queue *downloadTicket

	// ctx ends when the client cancels the download or its session ends; its cause says which.
	// Both are nil for a FileTransfer that was not made by newFileTransfer, which cannot be
	// cancelled.
	ctx    context.Context
	cancel context.CancelCauseFunc
}

// textDecoder and textEncoder convert the names of files from and to the client's text
// encoding. A FileTransfer that was not made by newFileTransfer leaves them as they are.
func (ft *FileTransfer) textDecoder() *encoding.Decoder {
	if ft.ClientConn == nil || ft.ClientConn.Server == nil || ft.ClientConn.TextDecoder() == nil {
		return encoding.Nop.NewDecoder()
	}
	return ft.ClientConn.TextDecoder()
}

func (ft *FileTransfer) textEncoder() *encoding.Encoder {
	if ft.ClientConn == nil || ft.ClientConn.Server == nil || ft.ClientConn.TextEncoder() == nil {
		return encoding.Nop.NewEncoder()
	}
	return ft.ClientConn.TextEncoder()
}

// cancelled returns a channel that is closed when the transfer is cancelled.
func (ft *FileTransfer) cancelled() <-chan struct{} {
	if ft.ctx == nil {
		return nil
	}
	return ft.ctx.Done()
}

// WriteCounter counts the number of bytes written to it.
type WriteCounter struct {
	mux   sync.Mutex
	Total int64 // Total # of bytes written
}

// Write implements the io.Writer interface.
//
// Always completes and never returns an error.
func (wc *WriteCounter) Write(p []byte) (int, error) {
	wc.mux.Lock()
	defer wc.mux.Unlock()
	n := len(p)
	wc.Total += int64(n)
	return n, nil
}

// NewFileTransfer creates a transfer and registers it. Each configure function runs before
// registration, so the transfer is complete before its reference number can be claimed.
func (cc *ClientConn) NewFileTransfer(transferType FileTransferType, fileroot string, fileName, filePath, size []byte, configure ...func(*FileTransfer)) *FileTransfer {
	return cc.newFileTransfer(transferType, fileroot, fileName, filePath, size, 0, configure...)
}

// NewFolderUploadTransfer registers a folder upload with its validated item count.
func (cc *ClientConn) NewFolderUploadTransfer(fileroot string, fileName, filePath, size []byte, itemCount int) *FileTransfer {
	return cc.newFileTransfer(FolderUpload, fileroot, fileName, filePath, size, itemCount)
}

func (cc *ClientConn) newFileTransfer(transferType FileTransferType, fileroot string, fileName, filePath, size []byte, itemCount int, configure ...func(*FileTransfer)) *FileTransfer {
	// Preserve the full length through queueing. A nil size means unknown.
	var transferSize []byte
	if len(size) == 1 || len(size) == 2 || len(size) == 4 {
		transferSize = binary.BigEndian.AppendUint32(nil, fieldNumber(size))
	}
	if len(size) == 8 && (cc.largeFiles || transferType == FolderDownload || transferType == FileDownload) {
		transferSize = bytes.Clone(size)
	}
	ft := &FileTransfer{
		largeFiles:       cc.largeFiles,
		FileName:         fileName,
		FileRoot:         fileroot,
		FilePath:         filePath,
		Type:             transferType,
		TransferSize:     transferSize,
		FolderItemCount:  itemCount,
		ClientConn:       cc,
		bytesSentCounter: &WriteCounter{},
	}
	ft.ctx, ft.cancel = context.WithCancelCause(context.Background())
	if transferType == BannerDownload {
		ft.bannerData = cc.Banner().Data
		ft.TransferSize = make([]byte, 4)
		binary.BigEndian.PutUint32(ft.TransferSize, uint32(len(ft.bannerData)))
	}
	for _, fn := range configure {
		fn(ft)
	}

	// A limited download is queued by QueueDownload once it has its reference number.
	if cc.Server.downloadQueue() != nil && queuedTransferType(ft) {
		ft.queue = newDownloadTicket()
	}

	cc.Server.FileTransferMgr.Add(ft)

	return ft
}

// String returns a string representation of a file transfer and its progress for display in the GetInfo window
// Example:
// MasterOfOrionII1.4.0. 0%   197.9M
func (ft *FileTransfer) String() string {
	trunc := fmt.Sprintf("%.21s", ft.FileName)
	// As 1.9.1 writes a line: "Big File              100% 600K".
	return fmt.Sprintf("%-21s %.3s%% %s\n", trunc, ft.percentComplete(), ft.formattedTransferSize())
}

func (ft *FileTransfer) length() (uint64, error) {
	if len(ft.TransferSize) == 8 {
		return binary.BigEndian.Uint64(ft.TransferSize), nil
	}
	n, err := (&hotline.Field{Data: ft.TransferSize}).DecodeUint32()
	return uint64(n), err
}

func (ft *FileTransfer) percentComplete() string {
	size, err := ft.length()
	if err != nil || size == 0 {
		return "?"
	}
	ft.bytesSentCounter.mux.Lock()
	defer ft.bytesSentCounter.mux.Unlock()
	return fmt.Sprintf(
		"%v",
		math.RoundToEven(float64(ft.bytesSentCounter.Total)/float64(size)*100),
	)
}

func (ft *FileTransfer) formattedTransferSize() string {
	size, err := ft.length()
	if err != nil {
		return "?"
	}
	sizeInKB := float32(size) / 1024
	if sizeInKB >= 1024 {
		return fmt.Sprintf("%.1fM", sizeInKB/1024)
	} else {
		return fmt.Sprintf("%.0fK", sizeInKB)
	}
}

func (ft *FileTransfer) ItemCount() int {
	return ft.FolderItemCount
}

type folderUpload struct {
	DataSize      [2]byte
	IsFolder      [2]byte
	PathItemCount [2]byte
	FileNamePath  []byte
}

// pathSegmentScanner implements bufio.SplitFunc for parsing path segments
func pathSegmentScanner(data []byte, _ bool) (advance int, token []byte, err error) {
	if len(data) < 3 {
		return 0, nil, nil
	}

	segLen := int(data[2])
	totalLen := 3 + segLen

	if len(data) < totalLen {
		return 0, nil, nil
	}

	return totalLen, data[0:totalLen], nil
}

// FormattedPath returns the item's path relative to the folder being uploaded, decoded from the
// client's text encoding. Every segment must be a single path component, so the item cannot leave
// that folder.
func (fu *folderUpload) FormattedPath(decoder *encoding.Decoder) (string, error) {
	pathItemLen := binary.BigEndian.Uint16(fu.PathItemCount[:])

	if pathItemLen == 0 {
		return "", nil
	}

	var pathSegments []string
	scanner := bufio.NewScanner(bytes.NewReader(fu.FileNamePath))
	scanner.Split(pathSegmentScanner)

	for scanner.Scan() && len(pathSegments) < int(pathItemLen) {
		segmentData := scanner.Bytes()
		if len(segmentData) >= 3 {
			segLen := int(segmentData[2])
			if len(segmentData) >= 3+segLen {
				segment, err := decodeName(decoder, segmentData[3:3+segLen])
				if err != nil {
					return "", fmt.Errorf("folder upload item: %w", err)
				}
				pathSegments = append(pathSegments, segment)
			}
		}
	}

	return joinNames(pathSegments...)
}

func DownloadHandler(w io.Writer, fullPath string, fileTransfer *FileTransfer, fs FileStore, rLogger *slog.Logger, preserveForks bool) error {
	fs = fileTransfer.ClientConn.storeForReads(fs, fileTransfer.FileRoot)
	hlFile, err := openDownload(fs, fullPath, fileTransfer.FileResumeData, fileTransfer.offset64, fileTransfer.textEncoder())
	if err != nil {
		return fmt.Errorf("reading file header: %w", err)
	}

	// The download reply announced the transfer size, and the download may have waited in the
	// queue since: a file that changed meanwhile no longer matches what the client expects.
	size, err := hlFile.downloadSize(fileTransfer.largeFiles, fileTransfer.Options != nil)
	if err != nil {
		return fmt.Errorf("transfer size: %w", err)
	}
	if announced, err := fileTransfer.length(); err == nil && size != announced {
		return fmt.Errorf("%w: %d bytes announced, %d now", ErrFileChanged, announced, size)
	}

	rLogger.Info("Download file", "filePath", fullPath)

	// If file transfer options are included, that means this is a "quick preview" request.  In this case skip sending
	// the flat file info and proceed directly to sending the file data.
	if fileTransfer.Options == nil {
		if err = writeBinary(w, hlFile.Ffo); err != nil {
			return fmt.Errorf("send flat file object: %v", err)
		}
	}

	file, err := hlFile.dataForkReader()
	if err != nil {
		return fmt.Errorf("open data fork reader: %v", err)
	}
	defer func() { _ = file.Close() }() // read-only: a close error loses nothing

	if err := sendFork(w, file, hlFile.dataOffset, hlFile.dataSize, fileTransfer.bytesSentCounter); err != nil {
		return fmt.Errorf("send data fork: %w", err)
	}

	if fileTransfer.Options != nil {
		return nil // a preview sends only the data fork
	}
	return sendRsrcFork(w, hlFile, fileTransfer.bytesSentCounter)
}

// sendFork skips the bytes the client already has and sends exactly the advertised remainder.
func sendFork(w io.Writer, r io.Reader, offset, size int64, counter io.Writer) error {
	if seeker, ok := r.(io.Seeker); ok && offset > 0 {
		if _, err := seeker.Seek(offset, io.SeekStart); err != nil {
			return fmt.Errorf("seek to resume offset: %w", err)
		}
	} else if _, err := io.CopyN(io.Discard, r, offset); err != nil {
		return fmt.Errorf("skip to resume offset: %w", err)
	}
	_, err := io.CopyN(w, io.TeeReader(r, counter), size)
	return err
}

// sendRsrcFork writes the resource fork header the flattened file object of hlFile gives, then
// as many bytes of the resource fork as it announces.
func sendRsrcFork(w io.Writer, hlFile *File, counter io.Writer) error {
	header := hlFile.Ffo.ResourceHeader
	if err := writeBinary(w, header); err != nil {
		return fmt.Errorf("send resource fork header: %w", err)
	}
	if hlFile.rsrcSize == 0 {
		return nil
	}
	rFile, err := hlFile.rsrcForkFile()
	if err != nil {
		return fmt.Errorf("open resource fork: %w", err)
	}
	defer func() { _ = rFile.Close() }() // read-only: a close error loses nothing
	if err := sendFork(w, rFile, hlFile.rsrcOffset, hlFile.rsrcSize, counter); err != nil {
		return fmt.Errorf("send resource fork: %w", err)
	}
	return nil
}

func UploadHandler(rwc io.ReadWriter, fullPath string, fileTransfer *FileTransfer, fileStore FileStore, rLogger *slog.Logger, preserveForks bool) error {
	var file io.WriteCloser

	// Check for existing file.  If found, do not proceed.  This is an invalid scenario, as the file upload transaction
	// handler should have returned an error to the client indicating there was an existing file present.
	_, err := fileStore.Stat(fullPath)
	if err == nil {
		return fmt.Errorf("existing file found: %s", fullPath)
	}

	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("check file existence: %w", err)
	}

	// Only a verified resume block permits appending to a large file.
	// The information and resource forks always arrive whole in that mode.
	var rsrcOffset int64
	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if fileTransfer.largeFiles {
		if fileTransfer.upload.resume {
			if err := fileTransfer.verifyPartial(fileStore, fullPath); err != nil {
				return err
			}
			flags = os.O_WRONLY | os.O_APPEND
		} else {
			flags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
		}
		if !fileTransfer.upload.flattened {
			return receiveRawUpload(rwc, fullPath, fileTransfer, fileStore, flags)
		}
	} else {
		// The client sends the file from the offset it was given when it asked to upload, or from the
		// start if it was given none. Bytes added to a partial file of another size, such as one that a
		// second upload of the same file has started since, would corrupt it.
		var offset int64
		if fileTransfer.FileResumeData != nil {
			for _, fork := range fileTransfer.FileResumeData.Forks {
				switch fork.Fork {
				case hotline.ForkTypeDATA:
					offset = int64(fork.Offset)
				case hotline.ForkTypeMACR:
					rsrcOffset = int64(fork.Offset)
				}
			}
		}
		var partialSize int64
		if info, err := fileStore.Stat(fullPath + IncompleteFileSuffix); err == nil {
			partialSize = info.Size()
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("check partial file: %w", err)
		}
		if partialSize != offset {
			return fmt.Errorf("partial file is %d bytes, but the upload starts at %d: %s", partialSize, offset, fullPath)
		}
	}
	file, err = fileStore.OpenFile(fullPath+IncompleteFileSuffix, flags, 0644)
	if err != nil {
		return fmt.Errorf("open partial upload: %w", err)
	}

	// Every writer is closed however the upload ends: one left open holds a descriptor, and on a
	// store that writes in the background, what writes for it. After a failed receive that also
	// saves what has come, for the upload to go on from.
	files := []io.Closer{file}
	closeAll := func() error {
		var errs []error
		for _, f := range files {
			errs = append(errs, f.Close())
		}
		return errors.Join(errs...)
	}

	f, err := NewFile(fileStore, fullPath, 0)
	if err != nil {
		return errors.Join(err, closeAll())
	}

	rLogger.Debug("File upload started", "dstFile", fullPath)

	var rForkWriter, iForkWriter = io.Discard, io.Discard
	if preserveForks {
		rFork, err := f.rsrcForkWriter(rsrcOffset)
		if err != nil {
			return errors.Join(err, closeAll())
		}
		files, rForkWriter = append(files, rFork), rFork

		iFork, err := f.InfoForkWriter()
		if err != nil {
			return errors.Join(err, closeAll())
		}
		files, iForkWriter = append(files, iFork), iFork
	}

	receiveErr := fileTransfer.receiveObject(rwc, hotline.ForkWriters{
		Data: io.MultiWriter(file, fileTransfer.bytesSentCounter),
		Rsrc: io.MultiWriter(rForkWriter, fileTransfer.bytesSentCounter),
		Info: iForkWriter,
	})
	// The writers are closed before the file is renamed: a store that keeps what it is given
	// only when the writer closes has nothing to rename until then.
	closeErr := closeAll()
	if receiveErr != nil {
		return fmt.Errorf("receive file: %w", errors.Join(receiveErr, closeErr))
	}
	if closeErr != nil {
		return fmt.Errorf("close file: %w", closeErr)
	}

	// Rename the temporary upload file to the final file name.
	if err := fileStore.Rename(fullPath+".incomplete", fullPath); err != nil {
		return fmt.Errorf("rename incomplete file: %v", err)
	}

	rLogger.Info("File upload complete", "dstFile", fullPath)

	return nil
}

func DownloadFolderHandler(rwc io.ReadWriter, fullPath string, fileTransfer *FileTransfer, fileStore FileStore, rLogger *slog.Logger, preserveForks bool) error {
	// Folder Download flow:
	// 1. Get filePath from the transfer
	// 2. Iterate over files
	// 3. For each file:
	// 	 Send file header to client
	// The client can reply in 3 ways:
	//
	// 1. If type is an odd number (unknown type?), or file download for the current file is completed:
	//		client sends []byte{0x00, 0x03} to tell the server to continue to the next file
	//
	// 2. If download of a file is to be resumed:
	//		client sends:
	//			[]byte{0x00, 0x02} // download folder action
	//			[2]byte // Resume data size
	//			[]byte file resume data (see myField_FileResumeData)
	//
	// 3. Otherwise, download of the file is requested and client sends []byte{0x00, 0x01}
	//
	// When download is requested (case 2 or 3), server replies with:
	// 			[4]byte - file size
	//			[]byte  - Flattened File Object
	//
	// After every file download, client could request next file with:
	// 			[]byte{0x00, 0x03}
	//
	// This notifies the server to send the next item header

	fileStore = fileTransfer.ClientConn.storeForReads(fileStore, fileTransfer.FileRoot)
	walkRoot, err := folderDownloadRoot(fileStore, fullPath)
	if err != nil {
		return err
	}

	rLogger.Info("Start folder download", "path", fullPath)

	nextAction := make([]byte, 2)
	if _, err := io.ReadFull(rwc, nextAction); err != nil {
		return err
	}

	return walkFolderDownload(fileStore, walkRoot, fileTransfer.largeFiles, func(fileStore FileStore, walkPath string, info fs.FileInfo, _ uint64) error {
		subPath, err := filepath.Rel(walkRoot, walkPath)
		if err != nil {
			return fmt.Errorf("map folder download path: %w", err)
		}

		fileHeader := hotline.FolderItemHeader{IsFolder: info.IsDir()}
		for _, name := range strings.Split(filepath.ToSlash(subPath), "/") {
			fileHeader.Path = append(fileHeader.Path, encodeNameLossy(fileTransfer.textEncoder(), name))
		}
		if err := writeBinary(rwc, fileHeader); err != nil {
			return fmt.Errorf("error sending file header: %w", err)
		}

		// Read the client's Next Action request
		if _, err := io.ReadFull(rwc, nextAction); err != nil {
			return err
		}

		var resume *hotline.FileResumeData

		switch hotline.FolderAction(binary.BigEndian.Uint16(nextAction)) {
		case hotline.FolderActionResumeFile:
			// get size of resumeData
			resumeDataByteLen := make([]byte, 2)
			if _, err := io.ReadFull(rwc, resumeDataByteLen); err != nil {
				return err
			}

			resumeDataLen := binary.BigEndian.Uint16(resumeDataByteLen)
			resumeDataBytes := make([]byte, resumeDataLen)
			if _, err := io.ReadFull(rwc, resumeDataBytes); err != nil {
				return err
			}

			resume = &hotline.FileResumeData{}
			if err := resume.UnmarshalBinary(resumeDataBytes); err != nil {
				return err
			}
		case hotline.FolderActionNextFile:
			// client asked to skip this file
			return nil
		}

		if info.IsDir() {
			return nil
		}

		hlFile, err := newDownloadFile(fileStore, walkPath, resume, fileTransfer.textEncoder())
		if err != nil {
			return err
		}
		transferSize, err := hlFile.downloadSize(fileTransfer.largeFiles, false)
		if err != nil {
			return err
		}

		rLogger.Info("File download started",
			"fileName", info.Name(),
			"TransferSize", fmt.Sprintf("%08x", transferSize),
		)

		// This advisory length always takes four bytes. Zero means read the
		// complete size from the fork headers.
		var itemSize uint32
		if transferSize <= math.MaxUint32 {
			itemSize = uint32(transferSize)
		}
		if _, err := rwc.Write(be32(itemSize)); err != nil {
			rLogger.Error("Error sending file size", "err", err)
			return fmt.Errorf("error sending file size: %w", err)
		}

		// Send ffo bytes to client
		err = writeBinary(rwc, hlFile.Ffo)
		if err != nil {
			return fmt.Errorf("error sending flat file object: %w", err)
		}

		file, err := hlFile.dataForkReader()
		if err != nil {
			return fmt.Errorf("error opening file: %w", err)
		}
		if err := sendFork(rwc, file, hlFile.dataOffset, hlFile.dataSize, fileTransfer.bytesSentCounter); err != nil {
			_ = file.Close()
			return fmt.Errorf("error sending file: %w", err)
		}
		if err := file.Close(); err != nil {
			return fmt.Errorf("error closing file: %w", err)
		}

		if err := sendRsrcFork(rwc, hlFile, fileTransfer.bytesSentCounter); err != nil {
			return err
		}

		// Read the client's Next Action request.  This is always 3, I think?
		if _, err := io.ReadFull(rwc, nextAction); err != nil && err != io.EOF {
			return fmt.Errorf("error reading client next action: %w", err)
		}

		return nil
	})
}

func UploadFolderHandler(rwc io.ReadWriter, fullPath string, fileTransfer *FileTransfer, fileStore FileStore, rLogger *slog.Logger, preserveForks bool) error {

	// Check if the target folder exists.  If not, create it.
	if _, err := fileStore.Stat(fullPath); os.IsNotExist(err) {
		if err := fileStore.Mkdir(fullPath, 0777); err != nil {
			return err
		}
	}

	// Begin the folder upload flow by sending the "next file action" to client
	if _, err := rwc.Write(hotline.FolderActionNextFile.Bytes()); err != nil {
		return err
	}

	fileSize := make([]byte, 4)

	for i := 0; i < fileTransfer.ItemCount(); i++ {
		//s.Stats.UploadCounter += 1

		var fu folderUpload
		if _, err := io.ReadFull(rwc, fu.DataSize[:]); err != nil {
			return err
		}
		if _, err := io.ReadFull(rwc, fu.IsFolder[:]); err != nil {
			return err
		}
		if _, err := io.ReadFull(rwc, fu.PathItemCount[:]); err != nil {
			return err
		}
		if binary.BigEndian.Uint16(fu.DataSize[:]) < 4 {
			return fmt.Errorf("invalid folder upload item header")
		}
		fu.FileNamePath = make([]byte, binary.BigEndian.Uint16(fu.DataSize[:])-4) // -4 to subtract the length of the DataSize and IsFolder fields
		if _, err := io.ReadFull(rwc, fu.FileNamePath); err != nil {
			return err
		}

		// Resolve the item path once. FormattedPath only returns paths within fullPath.
		itemRelPath, err := fu.FormattedPath(fileTransfer.textDecoder())
		if err != nil {
			return err
		}
		itemPath := path.Join(fullPath, itemRelPath)
		// A file without a path would be stored beside the uploaded folder, not in it.
		if itemRelPath == "" && fu.IsFolder != [2]byte{0, 1} {
			return fmt.Errorf("%w: folder upload item without a name", ErrInvalidPath)
		}

		if fu.IsFolder == [2]byte{0, 1} {
			if _, err := fileStore.Stat(itemPath); os.IsNotExist(err) {
				if err := fileStore.Mkdir(itemPath, 0777); err != nil {
					return err
				}
			}

			// Tell client to send next file
			if _, err := rwc.Write(hotline.FolderActionNextFile.Bytes()); err != nil {
				return err
			}
		} else {
			nextAction := hotline.FolderActionSendFile

			// Check if we have the full file already.  If so, send dlFldrAction_NextFile to client to skip.
			_, err := fileStore.Stat(itemPath)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err == nil {
				nextAction = hotline.FolderActionNextFile
			}

			//  Check if we have a partial file already.  If so, send dlFldrAction_ResumeFile to client to resume upload.
			incompleteFile, err := fileStore.Stat(itemPath + IncompleteFileSuffix)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			// RFLT within a folder has no 64-bit offset. Ask for a whole
			// object if the partial cannot be represented.
			if err == nil && nextAction != hotline.FolderActionNextFile && incompleteFile.Size() <= math.MaxUint32 {
				// RFLT cannot distinguish a fully resumed resource fork from
				// one that disappeared locally. If the last upload reached
				// MACR, request the entire item again, including fresh DATA.
				side := path.Join(path.Dir(itemPath), rsrcForkNamePrefix+path.Base(itemPath))
				resource, err := fileStore.Stat(side)
				switch {
				case errors.Is(err, fs.ErrNotExist), err == nil && resource.Size() == 0:
					nextAction = hotline.FolderActionResumeFile
				case err != nil:
					return err
				}
			}

			if _, err := rwc.Write(nextAction.Bytes()); err != nil {
				return err
			}

			switch nextAction {
			case hotline.FolderActionNextFile:
				continue
			case hotline.FolderActionResumeFile:
				fileResumeData := uploadResumeData(fileStore, itemPath, incompleteFile.Size(), false)
				b, err := fileResumeData.MarshalBinary()
				if err != nil {
					return err
				}

				bs := make([]byte, 2)
				binary.BigEndian.PutUint16(bs, uint16(len(b)))

				if _, err := rwc.Write(append(bs, b...)); err != nil {
					return err
				}

				if _, err := io.ReadFull(rwc, fileSize); err != nil {
					return err
				}

				if err := receiveFolderFile(rwc, itemPath, fileTransfer, fileStore, preserveForks, fileResumeData); err != nil {
					return fmt.Errorf("resumed file: %w", err)
				}

			case hotline.FolderActionSendFile:
				if _, err := io.ReadFull(rwc, fileSize); err != nil {
					return err
				}

				rLogger.Info("Starting file transfer", "path", itemPath, "fileNum", i+1, "fileSize", binary.BigEndian.Uint32(fileSize))

				if err := receiveFolderFile(rwc, itemPath, fileTransfer, fileStore, preserveForks, nil); err != nil {
					return err
				}
			}

			// Tell client to send next file. As Hotline Server 1.9.1, say nothing after the
			// last one: the connection closes.
			if i == fileTransfer.ItemCount()-1 {
				break
			}
			if _, err := rwc.Write(hotline.FolderActionNextFile.Bytes()); err != nil {
				return err
			}
		}
	}
	rLogger.Info("Folder upload complete")
	return nil
}

// receiveFolderFile receives one file of a folder upload, whole or from where its partial file
// ends, and gives it its final name. Both sidecars are always sent in full.
func receiveFolderFile(rwc io.Reader, itemPath string, fileTransfer *FileTransfer, fileStore FileStore, preserveForks bool, resume *hotline.FileResumeData) error {
	hlFile, err := NewFile(fileStore, itemPath, 0)
	if err != nil {
		return err
	}

	if resume != nil {
		// An intervening write invalidates the offset quoted for this item.
		partial, err := fileStore.Stat(hlFile.incompletePath)
		if err != nil {
			return err
		}
		if partial.Size() != int64(resume.Forks[0].Offset) {
			return errors.New("folder item changed during resume")
		}
	}
	data, err := hlFile.incFileWriter(resume != nil)
	if err != nil {
		return err
	}
	files := []io.Closer{data}
	// Every file is closed even after a failed receive, to save resumable progress on stores that
	// buffer writes.
	closeAll := func() error {
		var errs []error
		for _, f := range files {
			errs = append(errs, f.Close())
		}
		return errors.Join(errs...)
	}

	var rsrc, info = io.Discard, io.Discard
	if preserveForks {
		iFork, err := hlFile.InfoForkWriter()
		if err != nil {
			return errors.Join(err, closeAll())
		}
		files, info = append(files, iFork), iFork

		rFork, err := hlFile.rsrcForkWriter(0)
		if err != nil {
			return errors.Join(err, closeAll())
		}
		files, rsrc = append(files, rFork), rFork
	}

	receiveErr := fileTransfer.receiveObject(rwc, hotline.ForkWriters{
		Data: io.MultiWriter(data, fileTransfer.bytesSentCounter),
		Rsrc: io.MultiWriter(rsrc, fileTransfer.bytesSentCounter),
		Info: info,
	})
	closeErr := closeAll()
	if receiveErr != nil {
		return fmt.Errorf("receive file: %w", errors.Join(receiveErr, closeErr))
	}
	if closeErr != nil {
		return fmt.Errorf("close file: %w", closeErr)
	}

	// A previous attempt may have used a different preservation setting.
	if !preserveForks && hlFile.rsrcSize > 0 {
		if err := fileStore.Remove(hlFile.rsrcPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return fileStore.Rename(itemPath+IncompleteFileSuffix, itemPath)
}
