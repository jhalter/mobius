package mobius

import (
	"context"
	"time"

	"github.com/jhalter/hotline"
)

const (
	// defaultMaxTransactionsPerMinute is the limit when the config does not set one. It is Hotline
	// Server 1.9.1's limit.
	defaultMaxTransactionsPerMinute = 120

	// floodWindow is the period over which a session's transactions are counted.
	floodWindow = time.Minute
)

// floodCounter counts one session's transactions in consecutive windows, as Hotline Server 1.9.1
// does: a window starts with the first transaction after the last one ended. Every transaction
// counts, whatever its type. It is used only by the session's read loop, so it needs no lock.
type floodCounter struct {
	limit int // most transactions allowed in a window; 0 means unlimited
	start time.Time
	count int
}

// Start a fresh window on a limit change. Transactions allowed by the old
// policy must never trigger an immediate ban under the new one.
func (f *floodCounter) exceededAtLimit(now time.Time, limit int) bool {
	if f.limit != limit {
		*f = floodCounter{limit: limit}
	}
	return f.exceeded(now)
}

// exceeded counts a transaction received at now, and reports whether it goes over the limit.
func (f *floodCounter) exceeded(now time.Time) bool {
	if f.limit <= 0 {
		return false
	}
	if now.Sub(f.start) > floodWindow {
		f.start, f.count = now, 0
	}
	f.count++
	return f.count > f.limit
}

// banForFlooding temporarily bans cc's address and tells the user so. The caller then ends the
// session.
func (s *Server) banForFlooding(ctx context.Context, cc *ClientConn, limit int) {
	cc.Logger.Warn("Banning client for flooding", "name", string(cc.GetUserName()),
		"limit_per_minute", limit, "ban_duration", BanDuration)

	if s.BanList != nil {
		until := time.Now().Add(BanDuration)
		// Leave a longer ban, made while the session was open, as it is.
		banned, current := s.BanList.IsBanned(cc.IP())
		if !banned || (current != nil && current.Before(until)) {
			if err := s.BanList.Add(cc.IP(), &until); err != nil {
				cc.Logger.Error("Error saving ban", "err", err)
			}
		}
	}

	cc.Send(NewTransaction(hotline.TranServerMsg, cc.ID,
		hotline.NewField(hotline.FieldData, []byte(ErrMsgFloodBan)),
		hotline.NewField(hotline.FieldChatOptions, []byte{0, 0}),
	))
	// Ending the session closes the connection, so give the message time to be written.
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
	}
}
