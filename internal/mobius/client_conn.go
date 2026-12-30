package mobius

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jhalter/hotline"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/text/encoding"
)

var clientConnSortFunc = func(a, b *ClientConn) int {
	return cmp.Compare(
		uint16(a.ID),
		uint16(b.ID),
	)
}

// sendQueueDepth is the number of transactions that can be queued for delivery to a client before
// the client is considered too slow and is disconnected.
//
// It is well above the flood limit: the requests one session may send in a minute, all at once if
// it likes, each put at most one transaction in another client's queue, and that client is not
// slow for it.
const sendQueueDepth = 256

// ClientConn represents a client connected to a Server
type ClientConn struct {
	Connection io.ReadWriteCloser
	RemoteAddr string
	ID         hotline.ClientID
	// Version is the number in the login's Version field, and SentVersion whether the login had
	// the field at all: see oldClient.
	Version     uint16
	SentVersion bool
	// Negotiated once at login, before the connection is published.
	largeFiles bool
	fileSearch bool

	searchMu     sync.Mutex
	searchCancel context.CancelFunc // non-nil while this connection holds a search slot
	nextSearch   *searchRequest

	Server *Server

	// The following fields hold mutable session state guarded by mu.  They are read and written
	// by multiple goroutines (the client's own transaction loop, other clients' handlers, and the
	// server keepalive loop), so production code must use the accessor methods below.  Direct
	// field access is only safe before the connection is shared, e.g. in tests.
	Account   *Account
	Flags     hotline.UserFlags
	UserName  []byte
	Icon      uint16
	IdleTime  int
	AutoReply []byte

	// awaitingAgreement is set from the login until the user is present: see arrive.
	awaitingAgreement bool
	// agreed is set once the client's 121 Agreed has been taken, or when its login let it in
	// with a name and an icon as the 1.2.3 client's does. The original servers do not take the
	// transaction after that.
	agreed bool

	// askedName is the name the client last asked for, whether or not its account let it have
	// one of its own. The session takes it when the account gains the right to any name.
	askedName []byte

	ClientFileTransferMgr ClientFileTransferMgr

	Logger *slog.Logger

	mu           sync.RWMutex // guards the mutable session state fields above
	presenceMu   sync.Mutex   // orders the initial presence update before account-driven renames
	banner       *BannerImage // selection and source are guarded by mu
	bannerSource bannerSource

	sendCh     chan Transaction
	sendDone   chan struct{} // closed when the writer goroutine has stopped
	sendInit   sync.Once
	sendMu     sync.Mutex // guards sendClosed and close(sendCh)
	sendClosed bool
	closing    atomic.Bool // set before deliberately closing the underlying connection
	dismissed  atomic.Bool // set once the server has decided to end the session

	disconnectOnce sync.Once
	disconnected   atomic.Bool // set when the session has ended: see Disconnect
}

func (cc *ClientConn) initSendQueue() {
	cc.sendInit.Do(func() {
		cc.sendCh = make(chan Transaction, sendQueueDepth)
		cc.sendDone = make(chan struct{})
	})
}

// Send enqueues t for delivery to this client by its writer goroutine, preserving enqueue order.
// It never blocks: if the queue is full, the client is considered too slow and its connection is
// closed, which unblocks the client's read loop and triggers the usual Disconnect cleanup.
func (cc *ClientConn) Send(t Transaction) {
	cc.initSendQueue()

	cc.sendMu.Lock()
	defer cc.sendMu.Unlock()

	if cc.sendClosed {
		return
	}

	select {
	case cc.sendCh <- t:
	default:
		cc.sendClosed = true
		close(cc.sendCh)

		if cc.Logger != nil {
			cc.Logger.Warn("Send queue full; disconnecting slow client")
		}
		if cc.Connection != nil {
			_ = cc.closeConnection()
		}
	}
}

// closeSendQueue idempotently closes the send queue, stopping the client's writer goroutine after
// it drains any remaining queued transactions.
func (cc *ClientConn) closeSendQueue() {
	cc.initSendQueue()

	cc.sendMu.Lock()
	defer cc.sendMu.Unlock()

	if !cc.sendClosed {
		cc.sendClosed = true
		close(cc.sendCh)
	}
}

func (cc *ClientConn) closeConnection() error {
	cc.closing.Store(true)
	return cc.Connection.Close()
}

// Closing the send queue alone allows queued writes to finish and does not
// indicate an intentional socket closure. Server shutdown closes tracked sockets
// directly, so consult its shutdown state as well as this client's close flag.
func (cc *ClientConn) connectionClosing() bool {
	if cc.closing.Load() {
		return true
	}
	if cc.Server == nil {
		return false
	}
	cc.Server.activeConnsMu.Lock()
	defer cc.Server.activeConnsMu.Unlock()
	return cc.Server.connsClosed
}

// writeLoop is the single writer to cc.Connection.  Serializing all writes through one goroutine
// prevents concurrent sends from interleaving bytes within the connection's transaction framing.
// It runs until the send queue is closed or a write fails.
//
// A transaction that cannot be encoded, such as one with a field too long for the protocol, is
// not a write failure: it is logged and skipped, and the connection stays open. If it was a
// reply, the client is sent an error reply in its place so that it is not left waiting.
func (cc *ClientConn) writeLoop() {
	cc.initSendQueue()
	defer close(cc.sendDone)

	for t := range cc.sendCh {
		b, err := t.MarshalBinary()
		if err != nil {
			if cc.Logger != nil {
				cc.Logger.Error("Transaction could not be encoded", "transaction_id", t.ID,
					"transaction_type", uint16(t.Type), "is_reply", t.IsReply, "err", err)
			}
			if !t.IsReply {
				continue
			}
			b, err = Transaction{
				IsReply:   true,
				ID:        t.ID,
				ErrorCode: 1,
				Fields:    []hotline.Field{hotline.NewField(hotline.FieldError, []byte(ErrMsgReplyTooLarge))},
			}.MarshalBinary()
			if err != nil {
				continue
			}
		}
		if _, err := cc.Connection.Write(b); err != nil {
			if cc.Logger != nil {
				level := slog.LevelWarn
				if (errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe)) && cc.connectionClosing() {
					level = slog.LevelDebug
				}
				cc.Logger.Log(context.Background(), level, "Transaction write failed", "transaction_id", t.ID,
					"transaction_type", uint16(t.Type), "is_reply", t.IsReply, "err", err)
			}
			_ = cc.Connection.Close()
			return
		}
	}
}

func (cc *ClientConn) TextDecoder() *encoding.Decoder { return cc.Server.TextDecoder }
func (cc *ClientConn) TextEncoder() *encoding.Encoder { return cc.Server.TextEncoder }

// SetFlag sets or clears the user flag.
func (cc *ClientConn) SetFlag(flag hotline.UserFlags, on bool) {
	cc.mu.Lock()
	defer cc.mu.Unlock()

	cc.Flags.Set(flag, on)
}

// updateAccessFlags sets the user flags that show what the client's account may do.
func (cc *ClientConn) updateAccessFlags() {
	cc.mu.Lock()
	defer cc.mu.Unlock()

	access := cc.Account.Access
	cc.Flags.Set(hotline.UserFlagAdmin, access.IsSet(hotline.AccessDisconUser))
	cc.Flags.Set(userFlagAllAccess, hasAllAccess(access))
	cc.Flags.Set(userFlagNoAccess, access == hotline.AccessBitmap{})
}

// IsFlagSet reports whether the user flag is set.
func (cc *ClientConn) IsFlagSet(flag hotline.UserFlags) bool {
	cc.mu.RLock()
	defer cc.mu.RUnlock()

	return cc.Flags.IsSet(flag)
}

// GetFlags returns the user flags.
func (cc *ClientConn) GetFlags() hotline.UserFlags {
	cc.mu.RLock()
	defer cc.mu.RUnlock()

	return cc.Flags
}

// FlagBytes returns the user flags in their wire form, suitable for use as a transaction field.
func (cc *ClientConn) FlagBytes() []byte {
	cc.mu.RLock()
	defer cc.mu.RUnlock()

	return cc.Flags.Bytes()
}

// SetUserName sets the client's display name.
func (cc *ClientConn) SetUserName(name []byte) {
	cc.mu.Lock()
	defer cc.mu.Unlock()

	cc.UserName = name
}

// GetUserName returns the client's display name.  Callers must not modify the returned slice.
func (cc *ClientConn) GetUserName() []byte {
	cc.mu.RLock()
	defer cc.mu.RUnlock()

	return cc.UserName
}

// SetIcon sets the client's icon ID from a User Icon ID field. The user list holds exactly 2
// bytes for it, so the number is what is stored, whatever the client sent: its bytes are never
// stored as they come, which would let a client write extra ones, such as a forged admin flag and
// name, into the user list.
func (cc *ClientConn) SetIcon(icon []byte) {
	// A request without the field keeps the icon. One with the field sets the number in it, read
	// as the original servers read one: from one, two or four bytes, and 0 from any other size.
	if icon == nil {
		return
	}
	id := uint16(fieldNumber(icon))

	cc.mu.Lock()
	defer cc.mu.Unlock()

	cc.Icon = id
}

// GetIcon returns the client's icon ID.
func (cc *ClientConn) GetIcon() uint16 {
	cc.mu.RLock()
	defer cc.mu.RUnlock()

	return cc.Icon
}

// iconBytes returns the client's icon ID as the 2 bytes of a User Icon ID field.
func (cc *ClientConn) iconBytes() []byte {
	return binary.BigEndian.AppendUint16(nil, cc.GetIcon())
}

// setVersion records the Version field of a login. As the original servers read a number, it is
// taken from one, two or four bytes, and is 0 from any other size.
func (cc *ClientConn) setVersion(field []byte) {
	cc.SentVersion = field != nil
	cc.Version = uint16(min(fieldNumber(field), math.MaxUint16))
}

// oldClient reports whether the client logged in without a version, as the 1.2.3 client does.
func (cc *ClientConn) oldClient() bool {
	return !cc.SentVersion
}

// SetAutoReply sets the client's away auto-reply message.
func (cc *ClientConn) SetAutoReply(msg []byte) {
	cc.mu.Lock()
	defer cc.mu.Unlock()

	cc.AutoReply = msg
}

// GetAutoReply returns the client's away auto-reply message.  Callers must not modify the
// returned slice.
func (cc *ClientConn) GetAutoReply() []byte {
	cc.mu.RLock()
	defer cc.mu.RUnlock()

	return cc.AutoReply
}

// SetAccount attaches the authenticated account to the client.
func (cc *ClientConn) SetAccount(account *Account) {
	cc.mu.Lock()
	defer cc.mu.Unlock()

	cc.Account = account
}

// GetAccount returns the client's current account snapshot, or nil before login
// completes. Callers must not modify it.
func (cc *ClientConn) GetAccount() *Account {
	cc.mu.RLock()
	defer cc.mu.RUnlock()

	return cc.Account
}

// SetAccountAccess replaces the access bitmap on the client's account.
func (cc *ClientConn) SetAccountAccess(access hotline.AccessBitmap) {
	cc.mu.Lock()
	defer cc.mu.Unlock()

	updated := *cc.Account
	updated.Access = access
	cc.Account = &updated
}

// AccessBytes returns a copy of the account's access bitmap, suitable for use as a transaction
// field.  It returns nil before login completes.
func (cc *ClientConn) AccessBytes() []byte {
	cc.mu.RLock()
	defer cc.mu.RUnlock()

	if cc.Account == nil {
		return nil
	}
	access := cc.Account.Access
	return access[:]
}

func (cc *ClientConn) isSameClient(other *ClientConn) bool { return cc.ID == other.ID }

// arrive checks the name requested at Agreed or login. A banned user stays hidden.
func (cc *ClientConn) arrive() bool {
	asked := cc.nameAskedFor()
	if asked == nil {
		asked = cc.GetUserName()
	}
	cc.presenceMu.Lock()
	defer cc.presenceMu.Unlock()
	for {
		account := cc.GetAccount()
		name := asked
		if !account.Access.IsSet(hotline.AccessAnyName) {
			name = []byte(account.Name)
		}
		name = nickname(name)
		cc.SetUserName(name)
		banned := cc.nicknameBanned(asked)

		// Account edits skip users awaiting agreement. If one landed during the
		// ban lookup, retry before making the user visible or enforcing the ban.
		cc.mu.Lock()
		if cc.Account != account {
			cc.mu.Unlock()
			continue
		}
		cc.awaitingAgreement = banned
		cc.mu.Unlock()
		if !banned && cc.Server.Presence != nil {
			cc.Server.Presence.UserRenamed(account.Login, "", string(name), cc.IP())
		}
		return !banned
	}
}

// isPresent reports whether the user has arrived: see arrive.
func (cc *ClientConn) isPresent() bool {
	cc.mu.RLock()
	defer cc.mu.RUnlock()

	return !cc.awaitingAgreement
}

// isListed reports whether this session appears in the public user list. Hidden users still
// receive chat, news and other users' notices like anyone else who is present.
func (cc *ClientConn) isListed() bool {
	cc.mu.RLock()
	defer cc.mu.RUnlock()

	return !cc.awaitingAgreement && (cc.Account == nil || !cc.Account.HideFromUserList)
}

// userChangeFields describes this user in a 301 notification.
func (cc *ClientConn) userChangeFields() []hotline.Field {
	return []hotline.Field{
		hotline.NewField(hotline.FieldUserID, cc.ID.Bytes()),
		hotline.NewField(hotline.FieldUserIconID, cc.iconBytes()),
		hotline.NewField(hotline.FieldUserFlags, cc.FlagBytes()),
		hotline.NewField(hotline.FieldUserName, cc.GetUserName()),
	}
}

// userChangeNotices announces a new user to everyone else, or a change to an existing
// user to everyone including that user. Either notice adds the user to clients' lists.
func (cc *ClientConn) userChangeNotices(joining bool) (notices []Transaction) {
	if !cc.isListed() {
		return nil
	}
	fields := cc.userChangeFields()
	for _, other := range cc.Server.presentClients() {
		if joining && cc.isSameClient(other) {
			continue
		}
		notices = append(notices, NewTransaction(hotline.TranNotifyChangeUser, other.ID, fields...))
	}
	return notices
}

func (cc *ClientConn) notifyAwayChange() {
	if cc.isListed() {
		cc.SendAll(hotline.TranNotifyChangeUser, cc.userChangeFields()...)
	}
}

// incrementIdleTime adds interval seconds to the client's idle time.  It returns true if this
// crossed the idle threshold and marked the client as away, in which case the caller should
// notify other clients of the change.
func (cc *ClientConn) incrementIdleTime(interval int) bool {
	cc.mu.Lock()
	defer cc.mu.Unlock()

	cc.IdleTime += interval
	if cc.IdleTime > userIdleSeconds && !cc.Flags.IsSet(hotline.UserFlagAway) {
		cc.Flags.Set(hotline.UserFlagAway, true)
		return true
	}
	return false
}

// clearIdleAndAway resets the client's idle timer.  It returns true if the client was marked as
// away and is no longer, in which case the caller should notify other clients of the change.
func (cc *ClientConn) clearIdleAndAway() bool {
	cc.mu.Lock()
	defer cc.mu.Unlock()

	cc.IdleTime = 0
	if cc.Flags.IsSet(hotline.UserFlagAway) {
		cc.Flags.Set(hotline.UserFlagAway, false)
		return true
	}
	return false
}

func (cc *ClientConn) FileRoot() string {
	root := cc.Server.Config.FileRoot
	if account := cc.GetAccount(); account != nil && account.FileRoot != "" {
		root = cc.Server.resolveAccountFileRoot(account.FileRoot)
	}
	// A store that serves only the folders it is told of learns of an account's own root here.
	// Both roots are the operator's choice: no request can set either.
	if store, ok := cc.Server.FS.(rootedStore); ok {
		store.AllowRoot(root)
	}
	return root
}

// IP returns the IP address portion of the client's remote address.
func (cc *ClientConn) IP() string {
	ip, _, _ := net.SplitHostPort(cc.RemoteAddr)
	return ip
}

type ClientFileTransferMgr struct {
	transfers map[FileTransferType]map[FileTransferID]*FileTransfer

	mu sync.RWMutex
}

func NewClientFileTransferMgr() ClientFileTransferMgr {
	return ClientFileTransferMgr{
		transfers: map[FileTransferType]map[FileTransferID]*FileTransfer{
			FileDownload:   {},
			FileUpload:     {},
			FolderDownload: {},
			FolderUpload:   {},
			BannerDownload: {},
		},
	}
}

func (cftm *ClientFileTransferMgr) Add(ftType FileTransferType, ft *FileTransfer) {
	cftm.mu.Lock()
	defer cftm.mu.Unlock()

	cftm.transfers[ftType][ft.RefNum] = ft
}

func (cftm *ClientFileTransferMgr) Get(ftType FileTransferType) []FileTransfer {
	cftm.mu.Lock()
	defer cftm.mu.Unlock()

	fts := cftm.transfers[ftType]

	var transfers []FileTransfer
	for _, ft := range fts {
		transfers = append(transfers, *ft)
	}

	return transfers
}

// download returns the file or folder download with the given reference number, or nil.
func (cftm *ClientFileTransferMgr) download(id FileTransferID) *FileTransfer {
	cftm.mu.RLock()
	defer cftm.mu.RUnlock()

	if ft, ok := cftm.transfers[FileDownload][id]; ok {
		return ft
	}
	return cftm.transfers[FolderDownload][id]
}

// CancelDownload stops cc's download with the given reference number and frees its place in the
// download queue. It reports whether cc had such a download.
func (cc *ClientConn) CancelDownload(id FileTransferID) bool {
	ft := cc.ClientFileTransferMgr.download(id)
	if ft == nil {
		return false
	}
	// Cancel first: a connection that claims the transfer from here on sees that it is cancelled.
	if ft.cancel != nil {
		ft.cancel(ErrTransferCancelled)
	}
	cc.Server.withdrawTransfer(ft)
	cc.Server.downloadQueue().Release(ft)
	return true
}

// cancelAll stops every transfer of the client that has a connection, which is closed, and has
// any that is claimed from here on end as soon as it is. With uploads false, uploads are left to
// run.
func (cftm *ClientFileTransferMgr) cancelAll(cause error, uploads bool) {
	cftm.mu.RLock()
	defer cftm.mu.RUnlock()

	for ftType, transfers := range cftm.transfers {
		if !uploads && (ftType == FileUpload || ftType == FolderUpload) {
			continue
		}
		for _, ft := range transfers {
			if ft.cancel != nil {
				ft.cancel(cause)
			}
		}
	}
}

func (cftm *ClientFileTransferMgr) Delete(ftType FileTransferType, id FileTransferID) {
	cftm.mu.Lock()
	defer cftm.mu.Unlock()

	delete(cftm.transfers[ftType], id)
}

// SendAll sends a transaction to every present user, including cc.
func (cc *ClientConn) SendAll(t hotline.TranType, fields ...hotline.Field) {
	for _, c := range cc.Server.presentClients() {
		c.Send(NewTransaction(t, c.ID, fields...))
	}
}

// handleTransaction reports whether a registered handler returned normally. This
// does not imply application success or delivery of its queued responses.
func (cc *ClientConn) handleTransaction(transaction Transaction) (handled bool) {
	operation := transaction.Type.String()
	logger := cc.Logger.With("transaction_id", transaction.ID,
		"name", string(cc.GetUserName()))
	// Contain panics to the individual transaction so a single malformed request
	// cannot tear down the whole client connection.
	defer func() {
		if r := recover(); r != nil {
			handled = false
			logger.Error("Request failed", "operation", operation, "outcome", "panic", "err", r, "trace", string(debug.Stack()))
		}
	}()

	// Hotline Server 1.9.1 takes no notice of a transaction that is marked as a reply.
	if transaction.IsReply {
		logger.Debug("Reply ignored", "transaction_type", uint16(transaction.Type))
		return false
	}

	if handler, ok := cc.Server.handlers[transaction.Type]; ok {
		if transaction.Type != hotline.TranKeepAlive {
			logger.Info(operation)
		}

		for _, t := range handler(cc, &transaction) {
			cc.Server.Send(t)
		}
		// Download Info for a download queued by this request may only follow its reply.
		cc.Server.downloadQueue().Announce(cc)
		handled = true
	} else {
		logger.Warn("Request rejected", "outcome", "unsupported_transaction", "transaction_type", uint16(transaction.Type))
		for _, t := range cc.NewErrReply(&transaction, ErrMsgUnknownTransaction) {
			cc.Server.Send(t)
		}
	}

	if transaction.Type != hotline.TranKeepAlive {
		// Reset the user idle timer.  If the user was previously marked as away, notify other
		// connected clients that the user is no longer away.
		if cc.clearIdleAndAway() {
			cc.notifyAwayChange()
		}
	}
	return handled
}

func (cc *ClientConn) Authenticate(login string, password []byte) bool {
	if account := cc.Server.AccountManager.Get(login); account != nil {
		if bcrypt.CompareHashAndPassword([]byte(account.Password), cutPassword(password)) == nil {
			return true
		}
		// An account saved before passwords were cut has its password whole.
		return len(password) > maxPasswordLen &&
			bcrypt.CompareHashAndPassword([]byte(account.Password), password) == nil
	}

	return false
}

// Authorize checks if the user account has the specified permission
func (cc *ClientConn) Authorize(access hotline.Access) bool {
	cc.mu.RLock()
	defer cc.mu.RUnlock()

	if cc.Account == nil {
		return false
	}
	return cc.Account.Access.IsSet(access)
}

// Disconnect notifies other clients that a client has disconnected and closes the connection.
// Only the first of the calls to it and to sessionEnded has an effect: closing the connection
// also ends the session, which calls sessionEnded.
func (cc *ClientConn) Disconnect() {
	cc.disconnectOnce.Do(func() { cc.disconnect(true) })
}

// sessionEnded is Disconnect for a session whose connection has closed. Unless the server was
// ending the session, its uploads that are under way are left to finish. A client may close its
// session as soon as it has sent the last of a file, which the server may not have read yet:
// ending the upload then would leave a partial file with nothing to tell the client so.
func (cc *ClientConn) sessionEnded() {
	cc.disconnectOnce.Do(func() { cc.disconnect(cc.dismissed.Load()) })
}

// dismiss notes that the server is ending the session, for a caller that takes a moment to do
// so: the session's uploads then end with it even if the client closes its connection first.
func (cc *ClientConn) dismiss() {
	cc.dismissed.Store(true)
}

func (cc *ClientConn) disconnect(endUploads bool) {
	// What the client sent before it was disconnected and has not been read yet is not acted on.
	cc.disconnected.Store(true)
	cc.searchMu.Lock()
	if cc.searchCancel != nil {
		cc.searchCancel()
	}
	cc.nextSearch = nil
	cc.searchMu.Unlock()

	// Remove the client from the manager first so no new transactions are routed to it.
	cc.Server.ClientMgr.Delete(cc.ID)

	// A private chat closes when its last member is gone, however they left. Members who remain
	// are told, as in the original servers: clients do not take the user off a private chat's
	// list when they are told that the user left the server.
	if cc.Server.ChatMgr != nil {
		for chatID, members := range cc.Server.ChatMgr.LeaveAll(cc.ID) {
			for _, t := range chatLeftNotices(chatID, cc.ID, members) {
				cc.Server.Send(t)
			}
		}
	}

	// Reference numbers issued to this session stop working with it, and its queued downloads
	// leave the queue.
	cc.Server.downloadQueue().CancelClient(cc)
	if cc.Server.FileTransferMgr != nil {
		cc.Server.FileTransferMgr.RemovePending(cc)
	}
	// Its transfers that are under way end too: a transfer connection is not otherwise closed
	// until its client closes it. The uploads of a user who was not disconnected but left are
	// the exception. They go on for as long as data arrives. One that has stalled ends when its
	// read times out, and until then keeps its file and the folders above it from being renamed
	// or moved.
	cc.ClientFileTransferMgr.cancelAll(ErrTransferSessionEnded, endUploads)

	// Nobody was told of a user who never arrived, nor of a connection whose login was refused:
	// that one was never given an ID.
	if cc.ID != 0 && cc.isListed() {
		for _, t := range cc.NotifyOthers(NewTransaction(hotline.TranNotifyDeleteUser, 0, hotline.NewField(hotline.FieldUserID, cc.ID.Bytes()))) {
			cc.Server.Send(t)
		}
	}

	cc.closeSendQueue()

	if err := cc.closeConnection(); err != nil {
		cc.Server.Logger.Debug("error closing client connection", "remote_addr", cc.RemoteAddr)
	}
}

// dismissBanned tells the client that it is permanently banned and ends its session. It runs in the
// session's own goroutine, so nothing more is read from the client meanwhile.
func (cc *ClientConn) dismissBanned() {
	cc.dismiss()
	cc.Send(NewTransaction(hotline.TranServerMsg, cc.ID, hotline.NewField(hotline.FieldData, []byte(ErrMsgPermanentBan))))
	time.Sleep(time.Second) // for the message to be written
	cc.Disconnect()
}

// hangUpAfter sends the client the last it is to hear and ends its session as soon as that has
// been written, as the original servers do: at once, where a fixed wait would leave the session
// in use meanwhile. Whatever else is sent to the client after this is dropped.
func (cc *ClientConn) hangUpAfter(last ...Transaction) {
	cc.dismiss()
	for _, t := range last {
		cc.Send(t)
	}
	cc.closeSendQueue()
	go func() {
		select {
		case <-cc.sendDone:
		case <-time.After(2 * time.Second): // a client that does not read is not waited for
		}
		cc.Disconnect()
	}()
}

// askName notes the name the client asks for.
func (cc *ClientConn) askName(name []byte) {
	cc.mu.Lock()
	defer cc.mu.Unlock()

	cc.askedName = bytes.Clone(name)
}

// nameAskedFor returns the name the client last asked for, nil if it asked for none.
func (cc *ClientConn) nameAskedFor() []byte {
	cc.mu.RLock()
	defer cc.mu.RUnlock()

	return cc.askedName
}

// NotifyOthers returns transaction t addressed to every other present user.
func (cc *ClientConn) NotifyOthers(t Transaction) (trans []Transaction) {
	for _, c := range cc.Server.presentClients() {
		if c.ID != cc.ID {
			t.ClientID = c.ID
			trans = append(trans, t)
		}
	}
	return trans
}

// NewReply returns a reply Transaction with fields for the ClientConn
func (cc *ClientConn) NewReply(t *Transaction, fields ...hotline.Field) Transaction {
	return Transaction{
		IsReply:  true,
		ID:       t.ID,
		ClientID: cc.ID,
		Fields:   fields,
	}
}

// NewErrReply returns an error reply Transaction with errMsg
func (cc *ClientConn) NewErrReply(t *Transaction, errMsg string) []Transaction {
	return []Transaction{
		{
			ClientID:  cc.ID,
			IsReply:   true,
			ID:        t.ID,
			ErrorCode: 1,
			Fields: []hotline.Field{
				hotline.NewField(hotline.FieldError, []byte(errMsg)),
			},
		},
	}
}

const userInfoTemplate = `Nickname:   %s
Name:       %s
Account:    %s
Address:    %s

-------- File Downloads ---------

%s
------- Folder Downloads --------

%s
--------- File Uploads ----------

%s
-------- Folder Uploads ---------

%s
------- Waiting Downloads -------

%s`

func formatDownloadList(fts []FileTransfer) (s string) {
	if len(fts) == 0 {
		return "None.\n"
	}

	for _, dl := range fts {
		s += dl.String()
	}

	return s
}

func (cc *ClientConn) String() string {
	account := cc.GetAccount()

	// Queued downloads are listed under Waiting Downloads only.
	var waiting []FileTransfer
	queued := make(map[FileTransferID]bool)
	for _, ft := range cc.Server.downloadQueue().Waiting(cc) {
		waiting = append(waiting, *ft)
		queued[ft.RefNum] = true
	}
	started := func(fts []FileTransfer) []FileTransfer {
		return slices.DeleteFunc(fts, func(ft FileTransfer) bool { return queued[ft.RefNum] })
	}

	template := fmt.Sprintf(
		userInfoTemplate,
		cc.GetUserName(),
		account.Name,
		account.Login,
		cc.remoteHost(),
		formatDownloadList(started(cc.ClientFileTransferMgr.Get(FileDownload))),
		formatDownloadList(started(cc.ClientFileTransferMgr.Get(FolderDownload))),
		formatDownloadList(cc.ClientFileTransferMgr.Get(FileUpload)),
		formatDownloadList(cc.ClientFileTransferMgr.Get(FolderUpload)),
		formatDownloadList(waiting),
	)

	return strings.ReplaceAll(template, "\n", "\r")
}

// remoteHost is the client's address without its port, as the original servers show it.
func (cc *ClientConn) remoteHost() string {
	host, _, err := net.SplitHostPort(cc.RemoteAddr)
	if err != nil {
		return cc.RemoteAddr
	}
	return host
}

// takeAgreement reports whether a 121 Agreed from the client is to be acted on, and notes that
// one has been. The original servers answer a second one, or one from a client whose login
// already let it in, with "Unknown transaction type!" and change nothing.
func (cc *ClientConn) takeAgreement() bool {
	cc.mu.Lock()
	defer cc.mu.Unlock()

	if cc.agreed {
		return false
	}
	cc.agreed = true
	return true
}
