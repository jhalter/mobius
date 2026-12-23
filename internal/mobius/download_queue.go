package mobius

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jhalter/hotline"
)

// maxWaitingPerClient bounds how many downloads one session may have waiting for a slot. Queued
// downloads do not expire, and not every client tells the server when it cancels one that is
// waiting (see HandleCancelDownload), so without a bound one session could grow the queue
// indefinitely.
const maxWaitingPerClient = 50

// defaultClaimTimeout is how long a download that has its slot may go unclaimed. Clients connect
// within moments of hearing they may start; a download whose client never does, such as one
// cancelled without telling the server, would otherwise hold the slot.
const defaultClaimTimeout = 60 * time.Second

// ErrDownloadQueueFull is returned for a download that would wait while its session already has
// maxWaitingPerClient downloads waiting.
var ErrDownloadQueueFull = errors.New("too many downloads waiting in the queue")

// DownloadQueue enforces the MaxDownloads and MaxDownloadsPerClient limits. A download that
// would exceed either limit waits in a first-in, first-out queue, and its owner is told its
// position: in the reply to the download request (Waiting count, field 116) and then in a
// Download Info transaction (211) each time the position changes. Hotline clients open the
// transfer connection only once Download Info reports position 0.
//
// A download holds a slot from the moment it is let through until its transfer connection ends,
// or until its unused reference number is dropped. File and folder downloads are queued;
// previews, banners and uploads are not.
//
// Every change, and every message it causes, happens under mu, so a client's Download Info
// transactions are sent in the order its position changed. A new download is not announced
// until the reply that gives the client its reference number has been sent (see Announce):
// until then its changes are held back, and Announce sends the latest position if it differs
// from the one in the reply.
//
// Lock ordering: mu is taken before MemFileTransferMgr's lock (activation renews the pending
// transfer), never after it. The transfer manager learns whether a transfer is waiting from the
// transfer's own atomic state, without taking mu.
type DownloadQueue struct {
	maxTotal     int // 0 means unlimited
	maxPerClient int // 0 means unlimited
	stats        Counter

	// claimTimeout is how long a download that has its slot may go unclaimed before the slot is
	// freed. Zero selects defaultClaimTimeout; tests shorten it.
	claimTimeout time.Duration

	mu               sync.Mutex
	waiting          []*queuedDownload // oldest first
	entries          map[*FileTransfer]*queuedDownload
	active           int
	activePerClient  map[*ClientConn]int
	waitingPerClient map[*ClientConn]int
	unannounced      map[*ClientConn][]*queuedDownload
	unannouncedCount atomic.Int32 // lets Announce skip the lock when nothing is pending
}

type queuedDownload struct {
	ft        *FileTransfer
	active    bool
	position  int  // current position; 0 once active
	reported  int  // last position the client was told
	announced bool // the reply with the reference number has been sent
}

// downloadTicket is a queued download's state, shared by every copy of its FileTransfer.
type downloadTicket struct {
	ready chan struct{} // closed when the download gets a slot
	gone  chan struct{} // closed when it leaves the queue without one
	state atomic.Int32
}

const (
	ticketNew int32 = iota // registered, not yet queued
	ticketWaiting
	ticketActive
	ticketDone
)

func newDownloadTicket() *downloadTicket {
	return &downloadTicket{ready: make(chan struct{}), gone: make(chan struct{})}
}

// waitingForSlot reports whether ft is a download waiting in the queue. It takes no lock.
func (ft *FileTransfer) waitingForSlot() bool {
	return ft.queue != nil && ft.queue.state.Load() == ticketWaiting
}

func NewDownloadQueue(maxTotal, maxPerClient int, stats Counter) *DownloadQueue {
	return &DownloadQueue{
		maxTotal:         maxTotal,
		maxPerClient:     maxPerClient,
		stats:            stats,
		entries:          make(map[*FileTransfer]*queuedDownload),
		activePerClient:  make(map[*ClientConn]int),
		waitingPerClient: make(map[*ClientConn]int),
		unannounced:      make(map[*ClientConn][]*queuedDownload),
	}
}

// setLimits keeps all existing tickets, including transfers already granted
// a slot. Increasing a limit can release waiting clients immediately.
func (q *DownloadQueue) setLimits(total, perClient int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.maxTotal == total && q.maxPerClient == perClient {
		return
	}
	q.maxTotal, q.maxPerClient = total, perClient
	q.promote()
}

// queuedTransferType reports whether a transfer of this kind counts against the download limits.
// Previews, which set the file transfer options, are left out so a quick look never waits.
func queuedTransferType(ft *FileTransfer) bool {
	return (ft.Type == FileDownload || ft.Type == FolderDownload) && ft.Options == nil
}

// QueueDownload queues ft, a registered download, and returns its waiting count for the reply:
// 0 if it may start now, otherwise its 1-based position. Transfers that are not limited return
// 0. It returns ErrTransferOwnerGone if cc's session has ended, and ErrDownloadQueueFull if cc
// already has too many downloads waiting; either way ft's reference number is withdrawn.
func (cc *ClientConn) QueueDownload(ft *FileTransfer) (int, error) {
	q := cc.Server.downloadQueue()
	if q == nil || ft.queue == nil {
		return 0, nil
	}
	position, err := q.enqueue(ft)
	if err != nil {
		cc.Server.withdrawTransfer(ft)
	}
	return position, err
}

// withdrawTransfer removes ft's reference number if it is still pending, and reports whether it
// did.
func (s *Server) withdrawTransfer(ft *FileTransfer) bool {
	return s != nil && s.FileTransferMgr != nil && s.FileTransferMgr.Withdraw(ft)
}

// releaseIfUnclaimed frees the slot of a download whose client has not connected in time.
func (q *DownloadQueue) releaseIfUnclaimed(ft *FileTransfer) {
	if ft.ClientConn.Server.withdrawTransfer(ft) {
		q.Release(ft)
	}
}

func (q *DownloadQueue) enqueue(ft *FileTransfer) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	cc := ft.ClientConn
	// Disconnect removes the session before it cancels its downloads, so a download queued
	// after that point would never be released.
	if mgr := cc.Server.ClientMgr; mgr != nil && mgr.Get(cc.ID) != cc {
		ft.queue.state.Store(ticketDone)
		close(ft.queue.gone)
		return 0, ErrTransferOwnerGone
	}
	if !q.fits(cc) && q.waitingPerClient[cc] >= maxWaitingPerClient {
		ft.queue.state.Store(ticketDone)
		close(ft.queue.gone)
		return 0, ErrDownloadQueueFull
	}

	e := &queuedDownload{ft: ft}
	q.entries[ft] = e
	q.waiting = append(q.waiting, e)
	q.waitingPerClient[cc]++
	ft.queue.state.Store(ticketWaiting)
	q.promote()

	e.reported = e.position
	q.unannounced[cc] = append(q.unannounced[cc], e)
	q.unannouncedCount.Add(1)
	return e.position, nil
}

// Announce marks cc's new downloads as known to the client, once the replies carrying their
// reference numbers have been sent, and sends Download Info for any whose position changed
// since. The session calls it after sending the replies to each request.
func (q *DownloadQueue) Announce(cc *ClientConn) {
	if q == nil || q.unannouncedCount.Load() == 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()

	for _, e := range q.unannounced[cc] {
		q.unannouncedCount.Add(-1)
		if q.entries[e.ft] != e {
			continue // released before it was announced
		}
		e.announced = true
		q.notify(e)
	}
	delete(q.unannounced, cc)
}

// Release frees ft's slot, or removes it from the waiting list, and lets the next downloads
// start. It is safe to call more than once, and for transfers that were never queued. The
// caller must not hold MemFileTransferMgr's lock.
func (q *DownloadQueue) Release(ft *FileTransfer) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()

	e, ok := q.entries[ft]
	if !ok {
		return
	}
	q.remove(e)
	q.promote()
}

// CancelClient removes every waiting download of cc, waking any transfer connection that is
// waiting for one of them. Downloads that already hold a slot are not affected.
func (q *DownloadQueue) CancelClient(cc *ClientConn) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()

	var leaving []*queuedDownload
	for _, e := range q.waiting {
		if e.ft.ClientConn == cc {
			leaving = append(leaving, e)
		}
	}
	for _, e := range leaving {
		q.remove(e)
	}
	q.unannouncedCount.Add(-int32(len(q.unannounced[cc])))
	delete(q.unannounced, cc)
	q.promote()
}

// remove takes e out of the queue. A waiting download's transfer connection, if any, is told
// it will not start. The caller holds q.mu and runs promote afterwards.
func (q *DownloadQueue) remove(e *queuedDownload) {
	ft, cc := e.ft, e.ft.ClientConn
	delete(q.entries, ft)
	if e.active {
		q.active--
		decrement(q.activePerClient, cc)
	} else {
		q.waiting = deleteFirst(q.waiting, e)
		decrement(q.waitingPerClient, cc)
		close(ft.queue.gone)
	}
	ft.queue.state.Store(ticketDone)
}

// Wait blocks until ft may start. It returns ErrTransferOwnerGone if the download was removed
// from the queue first, or the context's error if ctx ends first. A transfer that is not
// limited, or was never passed to QueueDownload, returns at once. (Its client cannot connect
// before QueueDownload in the normal flow: the reference number is in the reply that follows.)
func (q *DownloadQueue) Wait(ctx context.Context, ft *FileTransfer) error {
	if ft.queue == nil || ft.queue.state.Load() == ticketNew {
		return nil
	}
	select {
	case <-ft.queue.ready:
		return nil
	case <-ft.queue.gone:
		return ErrTransferOwnerGone
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Waiting returns cc's downloads that are waiting for a slot, oldest first.
func (q *DownloadQueue) Waiting(cc *ClientConn) []*FileTransfer {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	var fts []*FileTransfer
	for _, e := range q.waiting {
		if e.ft.ClientConn == cc {
			fts = append(fts, e.ft)
		}
	}
	return fts
}

// promote starts every waiting download that fits under the limits, oldest first, renumbers
// the rest, and tells clients about the changes. A download held back only by its own client's
// limit does not hold up other clients' downloads behind it. The caller holds q.mu.
func (q *DownloadQueue) promote() {
	kept := make([]*queuedDownload, 0, len(q.waiting))
	for _, e := range q.waiting {
		if q.fits(e.ft.ClientConn) {
			q.activate(e)
			continue
		}
		kept = append(kept, e)
	}
	q.waiting = kept

	for i, e := range q.waiting {
		e.position = i + 1
		q.notify(e)
	}

	if q.stats != nil {
		q.stats.Set(StatWaitingDownloads, len(q.waiting))
	}
}

// activate gives e a slot. The caller holds q.mu.
func (q *DownloadQueue) activate(e *queuedDownload) {
	ft, cc := e.ft, e.ft.ClientConn
	decrement(q.waitingPerClient, cc)
	q.active++
	q.activePerClient[cc]++
	e.active = true
	e.position = 0

	// Restart the reference number's lifetime before the transfer stops counting as waiting:
	// until then the transfer manager cannot expire it, so it never sees the old deadline.
	if cc.Server != nil && cc.Server.FileTransferMgr != nil {
		cc.Server.FileTransferMgr.Renew(ft.RefNum)
	}
	ft.queue.state.Store(ticketActive)
	close(ft.queue.ready)
	q.notify(e)

	// A download claimed by then is unaffected: its reference number is no longer pending.
	timeout := q.claimTimeout
	if timeout <= 0 {
		timeout = defaultClaimTimeout
	}
	time.AfterFunc(timeout, func() { q.releaseIfUnclaimed(ft) })
}

// notify tells e's owner its position if it changed since the client was last told. Nothing is
// sent before the download is announced. The caller holds q.mu.
func (q *DownloadQueue) notify(e *queuedDownload) {
	if !e.announced || e.position == e.reported {
		return
	}
	e.reported = e.position
	cc := e.ft.ClientConn
	cc.Send(NewTransaction(hotline.TranDownloadInfo, cc.ID,
		hotline.NewField(hotline.FieldRefNum, e.ft.RefNum[:]),
		hotline.NewField(hotline.FieldWaitingCount, waitingCountBytes(e.position)),
	))
}

func (q *DownloadQueue) fits(cc *ClientConn) bool {
	if q.maxTotal > 0 && q.active >= q.maxTotal {
		return false
	}
	if q.maxPerClient > 0 && q.activePerClient[cc] >= q.maxPerClient {
		return false
	}
	return true
}

func decrement(counts map[*ClientConn]int, cc *ClientConn) {
	if counts[cc] <= 1 {
		delete(counts, cc)
		return
	}
	counts[cc]--
}

func deleteFirst(list []*queuedDownload, e *queuedDownload) []*queuedDownload {
	for i, x := range list {
		if x == e {
			return append(list[:i:i], list[i+1:]...)
		}
	}
	return list
}

// NewWaitingCountField returns the Waiting count field (116) for a queue position.
func NewWaitingCountField(position int) hotline.Field {
	return hotline.NewField(hotline.FieldWaitingCount, waitingCountBytes(position))
}

// waitingCountBytes encodes a queue position for field 116, capped at the largest 16-bit value.
func waitingCountBytes(position int) []byte {
	b := make([]byte, 2)
	binary.BigEndian.PutUint16(b, uint16(min(position, 0xFFFF)))
	return b
}
