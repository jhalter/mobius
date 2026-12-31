package mobius

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"path/filepath"

	"github.com/jhalter/hotline"
)

// Keep control-plane sizes separate from the handshake length. A resumed
// upload sends only the remainder, and the sender may restart it instead.
type uploadHeader struct {
	size      int64
	flattened bool
	resume    bool
}

func uploadTransferSize(cc *ClientConn, t *Transaction) ([]byte, bool) {
	legacy := t.Field(hotline.FieldTransferSize).Data
	wide := t.Field(hotline.FieldTransferSize64).Data
	if wide == nil {
		if len(legacy) > 4 {
			return nil, true
		}
		return legacy, true
	}
	if !cc.largeFiles || len(wide) != 8 || binary.BigEndian.Uint64(wide) > math.MaxInt64 {
		return nil, false
	}
	return transferLength(binary.BigEndian.Uint64(wide)), true
}

// Check authorization, direction and flags before consuming any extensions.
// The high half of the flags word is the classic transfer type, which a client
// may send or leave zero in either mode. It is not checked as flags.
func (ft *FileTransfer) readExtensions(r io.Reader, word, low uint32) error {
	flags := word & 0xffff
	if !ft.largeFiles || ft.Type == BannerDownload {
		if flags != 0 {
			return fmt.Errorf("unexpected transfer flags %#x", word)
		}
		return nil
	}
	allowed := hotline.TransferLargeFile | hotline.TransferSize64
	if ft.Type == FileUpload {
		allowed |= hotline.TransferFFO
		if ft.offset64 != nil && ft.partialDigest != nil {
			allowed |= hotline.TransferResume
		}
	}
	if flags&hotline.TransferLargeFile == 0 || flags&^allowed != 0 {
		return fmt.Errorf("invalid large transfer flags %#x", word)
	}
	// With an extended size the legacy length is zero or a copy of it, and
	// only the extended one counts.
	n := uint64(low)
	if flags&hotline.TransferSize64 != 0 {
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			return fmt.Errorf("transfer length: %w", err)
		}
		if n > math.MaxInt64 {
			return errors.New("transfer exceeds supported length")
		}
	}
	if ft.Type != FileUpload {
		// Only a file upload needs a length. For a download or a folder the
		// client may send zero, as in the classic protocol.
		if n == 0 {
			return nil
		}
		if expected, err := ft.length(); err == nil && n != expected {
			return fmt.Errorf("inconsistent transfer length %d, expected %d", n, expected)
		}
		return nil
	}
	ft.upload = uploadHeader{size: int64(n), flattened: flags&hotline.TransferFFO != 0, resume: flags&hotline.TransferResume != 0}
	if ft.upload.resume {
		var echoed hotline.PartialDigest
		if _, err := io.ReadFull(r, echoed[:]); err != nil {
			return fmt.Errorf("resume digest: %w", err)
		}
		if echoed != *ft.partialDigest || *ft.offset64 > math.MaxInt64-int64(n) {
			return errors.New("invalid upload resume block")
		}
	}
	return nil
}

func partialDigest(store FileStore, name string, n int64) (hotline.PartialDigest, error) {
	f, err := store.Open(name + IncompleteFileSuffix)
	if err != nil {
		return hotline.PartialDigest{}, err
	}
	defer func() { _ = f.Close() }()
	return hotline.UploadDigest(f, n, min(uint64(n), 65536))
}

// This runs under the server's upload lock. Verify both length and content
// again before opening ANY writer, including the metadata and resource forks.
func (ft *FileTransfer) verifyPartial(store FileStore, name string) error {
	info, err := store.Stat(name + IncompleteFileSuffix)
	if err != nil {
		return err
	}
	if ft.offset64 == nil || ft.partialDigest == nil || info.Size() != *ft.offset64 {
		return errors.New("partial size changed since resume request")
	}
	d, err := partialDigest(store, name, info.Size())
	if err != nil {
		return err
	}
	if d != *ft.partialDigest {
		return errors.New("partial contents changed since resume request")
	}
	return nil
}

// Raw uploads have no sidecars. An earlier interrupted flattened upload
// might have left some behind.
func receiveRawUpload(r io.Reader, name string, ft *FileTransfer, store FileStore, flags int) error {
	f, err := store.OpenFile(name+IncompleteFileSuffix, flags, 0644)
	if err != nil {
		return err
	}
	_, copyErr := io.CopyN(io.MultiWriter(f, ft.bytesSentCounter), r, ft.upload.size)
	if err := errors.Join(copyErr, f.Close()); err != nil {
		return err
	}
	for _, prefix := range []string{infoForkNamePrefix, rsrcForkNamePrefix} {
		side := filepath.Join(filepath.Dir(name), prefix+filepath.Base(name))
		if err := store.Remove(side); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return store.Rename(name+IncompleteFileSuffix, name)
}

func (ft *FileTransfer) receiveObject(r io.Reader, w hotline.ForkWriters) error {
	if !ft.largeFiles {
		return hotline.ReceiveFile(r, w)
	}
	if ft.Type == FolderUpload {
		return hotline.ReceiveLargeFile(r, w, -1)
	}
	return hotline.ReceiveLargeFile(r, w, ft.upload.size)
}
