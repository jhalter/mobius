package hotline

import (
	"context"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// failingListener returns a temporary accept error a fixed number of times, then reports that
// it is closed.
type failingListener struct {
	failures int
	calls    int
}

func (l *failingListener) Accept() (net.Conn, error) {
	l.calls++
	if l.calls <= l.failures {
		return nil, &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", syscall.EMFILE)}
	}
	return nil, net.ErrClosed
}

func (l *failingListener) Close() error   { return nil }
func (l *failingListener) Addr() net.Addr { return &net.TCPAddr{} }

// Running out of file descriptors made the transfer listener return, which stopped the whole
// server, and made the session listener spin. Both must back off and keep accepting.
func TestAcceptLoopsSurviveTemporaryErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		serve func(*Server, context.Context, net.Listener) error
	}{
		{"session port", (*Server).Serve},
		{"file transfer port", (*Server).ServeFileTransfers},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{Logger: NewTestLogger()}
			ln := &failingListener{failures: 3}

			start := time.Now()
			err := tc.serve(s, context.Background(), ln)

			assert.ErrorIs(t, err, net.ErrClosed, "only closing the listener may end the loop")
			assert.Equal(t, 4, ln.calls)
			assert.GreaterOrEqual(t, time.Since(start), 5*time.Millisecond+10*time.Millisecond+20*time.Millisecond)
		})
	}
}

func TestWaitAfterAcceptError(t *testing.T) {
	var delay time.Duration
	for _, want := range []time.Duration{5 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond} {
		assert.True(t, waitAfterAcceptError(context.Background(), &delay))
		assert.Equal(t, want, delay)
	}

	// The delay is capped, and a cancelled context ends the wait at once.
	delay = 800 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	assert.False(t, waitAfterAcceptError(ctx, &delay))
	assert.Equal(t, maxAcceptBackoff, delay)
	assert.Less(t, time.Since(start), 100*time.Millisecond)
}
