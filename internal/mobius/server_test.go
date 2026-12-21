package mobius

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jhalter/go-hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/time/rate"
)

type mockReadWriter struct {
	RBuf bytes.Buffer
	WBuf *bytes.Buffer
}

func (mrw mockReadWriter) Read(p []byte) (n int, err error) {
	return mrw.RBuf.Read(p)
}

func (mrw mockReadWriter) Write(p []byte) (n int, err error) {
	return mrw.WBuf.Write(p)
}

func TestServer_handleFileTransfer(t *testing.T) {
	type fields struct {
		ThreadedNews    *ThreadedNews
		FileTransferMgr FileTransferMgr
		Config          Config
		ConfigDir       string
		Stats           *Stats
		Logger          *slog.Logger
		FS              FileStore
	}
	type args struct {
		ctx context.Context
		rwc io.ReadWriter
	}
	tests := []struct {
		name     string
		fields   fields
		args     args
		wantErr  assert.ErrorAssertionFunc
		wantDump string
	}{
		{
			name: "with invalid protocol",
			args: args{
				ctx: func() context.Context {
					ctx := context.Background()
					ctx = context.WithValue(ctx, contextKeyReq, requestCtx{})
					return ctx
				}(),
				rwc: func() io.ReadWriter {
					mrw := mockReadWriter{}
					mrw.WBuf = &bytes.Buffer{}
					mrw.RBuf.Write(
						[]byte{
							0, 0, 0, 0,
							0, 0, 0, 5,
							0, 0, 0x01, 0,
							0, 0, 0, 0,
						},
					)
					return mrw
				}(),
			},
			wantErr: assert.Error,
		},
		{
			name: "with invalid transfer Type",
			fields: fields{
				FileTransferMgr: NewMemFileTransferMgr(),
			},
			args: args{
				ctx: func() context.Context {
					ctx := context.Background()
					ctx = context.WithValue(ctx, contextKeyReq, requestCtx{})
					return ctx
				}(),
				rwc: func() io.ReadWriter {
					mrw := mockReadWriter{}
					mrw.WBuf = &bytes.Buffer{}
					mrw.RBuf.Write(
						[]byte{
							0x48, 0x54, 0x58, 0x46,
							0, 0, 0, 5,
							0, 0, 0x01, 0,
							0, 0, 0, 0,
						},
					)
					return mrw
				}(),
			},
			wantErr: assert.Error,
		},
		{
			name: "file download",
			fields: fields{
				FS:     &OSFileStore{},
				Logger: NewTestLogger(),
				Stats:  NewStats(),
				FileTransferMgr: &MemFileTransferMgr{
					fileTransfers: map[FileTransferID]pendingTransfer{
						{0, 0, 0, 5}: {expires: time.Now().Add(time.Hour), ft: &FileTransfer{
							RefNum:   [4]byte{0, 0, 0, 5},
							Type:     hotline.FileDownload,
							FileName: []byte("testfile-8b"),
							FilePath: []byte{},
							FileRoot: func() string {
								path, _ := os.Getwd()
								return path + "/test/config/Files"
							}(),
							ClientConn: &ClientConn{
								Account: &Account{
									Login: "foo",
								},
								ClientFileTransferMgr: ClientFileTransferMgr{
									transfers: map[hotline.FileTransferType]map[FileTransferID]*FileTransfer{
										hotline.FileDownload: {
											[4]byte{0, 0, 0, 5}: &FileTransfer{},
										},
									},
								},
							},
							bytesSentCounter: &WriteCounter{},
						}},
					},
				},
			},
			args: args{
				ctx: func() context.Context {
					ctx := context.Background()
					ctx = context.WithValue(ctx, contextKeyReq, requestCtx{})
					return ctx
				}(),
				rwc: func() io.ReadWriter {
					mrw := mockReadWriter{}
					mrw.WBuf = &bytes.Buffer{}
					mrw.RBuf.Write(
						[]byte{
							0x48, 0x54, 0x58, 0x46,
							0, 0, 0, 5,
							0, 0, 0x01, 0,
							0, 0, 0, 0,
						},
					)
					return mrw
				}(),
			},
			wantErr: assert.NoError,
			wantDump: `00000000  46 49 4c 50 00 01 00 00  00 00 00 00 00 00 00 00  |FILP............|
00000010  00 00 00 00 00 00 00 02  49 4e 46 4f 00 00 00 00  |........INFO....|
00000020  00 00 00 00 00 00 00 55  41 4d 41 43 54 45 58 54  |.......UAMACTEXT|
00000030  54 54 58 54 00 00 00 00  00 00 01 00 00 00 00 00  |TTXT............|
00000040  00 00 00 00 00 00 00 00  00 00 00 00 00 00 00 00  |................|
00000050  00 00 00 00 00 00 00 00  00 00 00 00 00 00 00 00  |................|
00000060  00 00 00 00 00 00 00 00  00 00 00 00 00 00 00 0b  |................|
00000070  74 65 73 74 66 69 6c 65  2d 38 62 00 00 44 41 54  |testfile-8b..DAT|
00000080  41 00 00 00 00 00 00 00  00 00 00 00 08 7c 39 e0  |A............|9.|
00000090  bc 64 e2 cd de 4d 41 43  52 00 00 00 00 00 00 00  |.d...MACR.......|
000000a0  00 00 00 00 00                                    |.....|
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{
				FileTransferMgr: tt.fields.FileTransferMgr,
				Config:          tt.fields.Config,
				Logger:          tt.fields.Logger,
				Stats:           tt.fields.Stats,
				FS:              tt.fields.FS,
				TextDecoder:     charmap.Macintosh.NewDecoder(),
				TextEncoder:     charmap.Macintosh.NewEncoder(),
				ClientMgr:       NewMemClientMgr(),
			}
			// Transfers are only served to connected sessions.
			if m, ok := tt.fields.FileTransferMgr.(*MemFileTransferMgr); ok {
				for _, p := range m.fileTransfers {
					s.ClientMgr.Add(p.ft.ClientConn)
				}
			}

			tt.wantErr(t, s.handleFileTransfer(tt.args.ctx, tt.args.rwc), fmt.Sprintf("handleFileTransfer(%v, %v)", tt.args.ctx, tt.args.rwc))

			assertTransferBytesEqual(t, tt.wantDump, tt.args.rwc.(mockReadWriter).WBuf.Bytes())
		})
	}
}

func TestNewServer_Encoding(t *testing.T) {
	tests := []struct {
		name        string
		encoding    string
		wantDecoder *encoding.Decoder
		wantEncoder *encoding.Encoder
	}{
		{
			name:        "default empty string uses Mac Roman",
			encoding:    "",
			wantDecoder: charmap.Macintosh.NewDecoder(),
			wantEncoder: charmap.Macintosh.NewEncoder(),
		},
		{
			name:        "macintosh uses Mac Roman",
			encoding:    "macintosh",
			wantDecoder: charmap.Macintosh.NewDecoder(),
			wantEncoder: charmap.Macintosh.NewEncoder(),
		},
		{
			name:        "utf8 uses Nop (pass-through)",
			encoding:    "utf8",
			wantDecoder: encoding.Nop.NewDecoder(),
			wantEncoder: encoding.Nop.NewEncoder(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, err := NewServer(WithConfig(Config{Encoding: tt.encoding}))
			assert.NoError(t, err)

			// Verify encoder/decoder behavior by round-tripping a Mac Roman byte.
			// 0x8e is Mac Roman for "é".
			input := string([]byte{0x8e})

			gotDec, err := srv.TextDecoder.String(input)
			assert.NoError(t, err)
			wantDec, err := tt.wantDecoder.String(input)
			assert.NoError(t, err)
			assert.Equal(t, wantDec, gotDec)

			gotEnc, err := srv.TextEncoder.String("é")
			assert.NoError(t, err)
			wantEnc, err := tt.wantEncoder.String("é")
			assert.NoError(t, err)
			assert.Equal(t, wantEnc, gotEnc)
		})
	}
}

func TestParseTrackerPassword(t *testing.T) {
	tests := []struct {
		name         string
		trackerAddr  string
		wantPassword string
	}{
		{
			name:         "tracker address with password",
			trackerAddr:  "tracker.example.com:5500:mypassword",
			wantPassword: "mypassword",
		},
		{
			name:         "tracker address without password",
			trackerAddr:  "tracker.example.com:5500",
			wantPassword: "",
		},
		{
			name:         "tracker address with empty password",
			trackerAddr:  "tracker.example.com:5500:",
			wantPassword: "",
		},
		{
			name:         "tracker address with password containing special characters",
			trackerAddr:  "tracker.example.com:5500:pass@word#123",
			wantPassword: "pass@word#123",
		},
		{
			name:         "tracker address with password containing colons",
			trackerAddr:  "tracker.example.com:5500:pass:word:123",
			wantPassword: "pass:word:123",
		},
		{
			name:         "IPv4 address with password",
			trackerAddr:  "192.168.1.100:5500:secret",
			wantPassword: "secret",
		},
		{
			name:         "IPv4 address without password",
			trackerAddr:  "192.168.1.100:5500",
			wantPassword: "",
		},
		{
			name:         "malformed address - no port",
			trackerAddr:  "tracker.example.com",
			wantPassword: "",
		},
		{
			name:         "malformed address - empty string",
			trackerAddr:  "",
			wantPassword: "",
		},
		{
			name:         "malformed address - only colons",
			trackerAddr:  ":::",
			wantPassword: ":",
		},
		{
			name:         "IPv6 address handling (edge case - not properly supported)",
			trackerAddr:  "[::1]:5500:password",
			wantPassword: "1]:5500:password", // IPv6 addresses aren't properly handled by simple colon splitting
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseTrackerPassword(tt.trackerAddr)
			assert.Equal(t, tt.wantPassword, got)
		})
	}
}

// MockTrackerRegistrar is a mock implementation of TrackerRegistrar for testing
type MockTrackerRegistrar struct {
	RegisterCalls []RegisterCall
	RegisterFunc  func(tracker string, registration *hotline.TrackerRegistration) error
}

type RegisterCall struct {
	Tracker      string
	Registration *hotline.TrackerRegistration
}

func (m *MockTrackerRegistrar) Register(tracker string, registration *hotline.TrackerRegistration) error {
	// Record the call
	m.RegisterCalls = append(m.RegisterCalls, RegisterCall{
		Tracker:      tracker,
		Registration: registration,
	})

	// Use custom function if provided, otherwise return nil (success)
	if m.RegisterFunc != nil {
		return m.RegisterFunc(tracker, registration)
	}
	return nil
}

func (m *MockTrackerRegistrar) Reset() {
	m.RegisterCalls = nil
	m.RegisterFunc = nil
}

func TestServer_registerWithTrackers(t *testing.T) {
	tests := []struct {
		name                      string
		config                    Config
		wantImmediateRegistration bool
		wantTrackerCalls          []string
		mockRegisterFunc          func(tracker string, registration *hotline.TrackerRegistration) error
		expectError               bool
	}{
		{
			name: "disabled tracker registration",
			config: Config{
				EnableTrackerRegistration: false,
				Trackers:                  []string{"tracker1.example.com:5500", "tracker2.example.com:5500:password"},
			},
			wantImmediateRegistration: false,
			wantTrackerCalls:          []string{},
		},
		{
			name: "enabled tracker registration with multiple trackers",
			config: Config{
				EnableTrackerRegistration: true,
				Trackers:                  []string{"tracker1.example.com:5500", "tracker2.example.com:5500:password"},
				Name:                      "Test Server",
				Description:               "Test Description",
			},
			wantImmediateRegistration: true,
			wantTrackerCalls:          []string{"tracker1.example.com:5500", "tracker2.example.com:5500:password"},
		},
		{
			name: "enabled tracker registration with empty tracker list",
			config: Config{
				EnableTrackerRegistration: true,
				Trackers:                  []string{},
				Name:                      "Test Server",
				Description:               "Test Description",
			},
			wantImmediateRegistration: true,
			wantTrackerCalls:          []string{},
		},
		{
			name: "tracker registration with network errors",
			config: Config{
				EnableTrackerRegistration: true,
				Trackers:                  []string{"tracker1.example.com:5500"},
				Name:                      "Test Server",
				Description:               "Test Description",
			},
			wantImmediateRegistration: true,
			wantTrackerCalls:          []string{"tracker1.example.com:5500"},
			mockRegisterFunc: func(tracker string, registration *hotline.TrackerRegistration) error {
				return assert.AnError // Simulate network error
			},
			expectError: false, // Errors are logged but don't stop the function
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create mock registrar
			mockRegistrar := &MockTrackerRegistrar{
				RegisterFunc: tt.mockRegisterFunc,
			}

			// Create server with mock registrar
			server, err := NewServer(
				WithConfig(tt.config),
				WithLogger(NewTestLogger()),
				WithTrackerRegistrar(mockRegistrar),
			)
			assert.NoError(t, err)

			// Create a context that we can cancel
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// Start the registerWithTrackers function in a goroutine
			done := make(chan struct{})
			go func() {
				defer close(done)
				server.registerWithTrackers(ctx)
			}()

			// Give it a moment to do the immediate registration
			time.Sleep(100 * time.Millisecond)

			// Cancel the context to stop the goroutine
			cancel()

			// Wait for the goroutine to finish (should be quick after cancellation)
			select {
			case <-done:
				// Success
			case <-time.After(1 * time.Second):
				t.Fatal("registerWithTrackers did not exit after context cancellation")
			}

			// Verify the calls made to the mock registrar
			assert.Len(t, mockRegistrar.RegisterCalls, len(tt.wantTrackerCalls))

			for i, expectedTracker := range tt.wantTrackerCalls {
				if i < len(mockRegistrar.RegisterCalls) {
					call := mockRegistrar.RegisterCalls[i]
					assert.Equal(t, expectedTracker, call.Tracker)
					assert.Equal(t, tt.config.Name, call.Registration.Name)
					assert.Equal(t, tt.config.Description, call.Registration.Description)
					assert.Equal(t, parseTrackerPassword(expectedTracker), call.Registration.Password)
				}
			}
		})
	}
}

func TestServer_registerWithTrackers_ContextCancellation(t *testing.T) {
	tests := []struct {
		name          string
		cancelAfter   time.Duration
		expectedCalls int // Number of expected registration calls before cancellation
		trackerCount  int
	}{
		{
			name:          "immediate cancellation",
			cancelAfter:   10 * time.Millisecond,
			expectedCalls: 2, // Should complete immediate registration
			trackerCount:  2,
		},
		{
			name:          "cancellation after first ticker",
			cancelAfter:   100 * time.Millisecond,
			expectedCalls: 2, // Should only do immediate registration within 100ms
			trackerCount:  2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRegistrar := &MockTrackerRegistrar{}
			config := Config{
				EnableTrackerRegistration: true,
				Trackers:                  make([]string, tt.trackerCount),
				Name:                      "Test Server",
				Description:               "Test Description",
			}

			// Fill trackers array
			for i := 0; i < tt.trackerCount; i++ {
				config.Trackers[i] = fmt.Sprintf("tracker%d.example.com:5500", i+1)
			}

			server, err := NewServer(
				WithConfig(config),
				WithLogger(NewTestLogger()),
				WithTrackerRegistrar(mockRegistrar),
			)
			assert.NoError(t, err)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			done := make(chan struct{})
			go func() {
				defer close(done)
				server.registerWithTrackers(ctx)
			}()

			// Wait for the specified time then cancel
			time.Sleep(tt.cancelAfter)
			cancel()

			// Wait for graceful shutdown
			select {
			case <-done:
				// Success
			case <-time.After(1 * time.Second):
				t.Fatal("registerWithTrackers did not exit after context cancellation")
			}

			// Verify that the function respects context cancellation
			assert.Equal(t, tt.expectedCalls, len(mockRegistrar.RegisterCalls))
		})
	}
}

func TestServer_registerWithTrackers_PeriodicRegistration(t *testing.T) {
	t.Skip("Skipping timing-sensitive test - would take 5+ minutes to run reliably")

	// This test would verify that periodic re-registration happens every trackerUpdateFrequency seconds
	// but it's impractical to run in normal test suites due to the 300-second interval

	mockRegistrar := &MockTrackerRegistrar{}
	config := Config{
		EnableTrackerRegistration: true,
		Trackers:                  []string{"tracker1.example.com:5500"},
		Name:                      "Test Server",
		Description:               "Test Description",
	}

	server, err := NewServer(
		WithConfig(config),
		WithLogger(NewTestLogger()),
		WithTrackerRegistrar(mockRegistrar),
	)
	assert.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		server.registerWithTrackers(ctx)
	}()

	// Wait for timeout or completion
	<-ctx.Done()

	// Should have done immediate registration only (1 call) in 10 seconds
	// since trackerUpdateFrequency is 300 seconds
	assert.Equal(t, 1, len(mockRegistrar.RegisterCalls))
}

func TestServer_registerWithTrackers_ErrorHandling(t *testing.T) {
	tests := []struct {
		name             string
		trackers         []string
		mockRegisterFunc func(tracker string, registration *hotline.TrackerRegistration) error
		expectPanic      bool
	}{
		{
			name:     "handles network errors gracefully",
			trackers: []string{"tracker1.example.com:5500", "tracker2.example.com:5500:password"},
			mockRegisterFunc: func(tracker string, registration *hotline.TrackerRegistration) error {
				if tracker == "tracker1.example.com:5500" {
					return fmt.Errorf("network error: connection refused")
				}
				return nil // Second tracker succeeds
			},
			expectPanic: false,
		},
		{
			name:     "handles all trackers failing",
			trackers: []string{"tracker1.example.com:5500", "tracker2.example.com:5500"},
			mockRegisterFunc: func(tracker string, registration *hotline.TrackerRegistration) error {
				return fmt.Errorf("network error")
			},
			expectPanic: false,
		},
		{
			name:     "handles empty tracker addresses",
			trackers: []string{"", "valid.tracker.com:5500", ""},
			mockRegisterFunc: func(tracker string, registration *hotline.TrackerRegistration) error {
				if tracker == "" {
					return fmt.Errorf("invalid tracker address")
				}
				return nil
			},
			expectPanic: false,
		},
		{
			name:     "handles malformed tracker addresses",
			trackers: []string{"invalid-address", "another:invalid", "valid.tracker.com:5500:password"},
			mockRegisterFunc: func(tracker string, registration *hotline.TrackerRegistration) error {
				return nil // Accept all for this test
			},
			expectPanic: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRegistrar := &MockTrackerRegistrar{
				RegisterFunc: tt.mockRegisterFunc,
			}

			config := Config{
				EnableTrackerRegistration: true,
				Trackers:                  tt.trackers,
				Name:                      "Test Server",
				Description:               "Test Description",
			}

			server, err := NewServer(
				WithConfig(config),
				WithLogger(NewTestLogger()),
				WithTrackerRegistrar(mockRegistrar),
			)
			assert.NoError(t, err)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			if tt.expectPanic {
				assert.Panics(t, func() {
					server.registerWithTrackers(ctx)
				})
				return
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				server.registerWithTrackers(ctx)
			}()

			// Give it time to process
			time.Sleep(50 * time.Millisecond)
			cancel()

			select {
			case <-done:
				// Success - function completed without panicking
			case <-time.After(1 * time.Second):
				t.Fatal("registerWithTrackers did not exit after context cancellation")
			}

			// Verify all trackers were attempted
			assert.Equal(t, len(tt.trackers), len(mockRegistrar.RegisterCalls))
		})
	}
}

func TestServer_registerWithTrackers_EdgeCases(t *testing.T) {
	tests := []struct {
		name           string
		config         Config
		expectedCalls  int
		validateResult func(t *testing.T, calls []RegisterCall)
	}{
		{
			name: "server with zero port",
			config: Config{
				EnableTrackerRegistration: true,
				Trackers:                  []string{"tracker.example.com:5500"},
				Name:                      "Test Server",
				Description:               "Test Description",
			},
			expectedCalls: 1,
			validateResult: func(t *testing.T, calls []RegisterCall) {
				assert.Equal(t, uint16(0), calls[0].Registration.Port)
			},
		},
		{
			name: "server with very long name and description",
			config: Config{
				EnableTrackerRegistration: true,
				Trackers:                  []string{"tracker.example.com:5500"},
				Name:                      strings.Repeat("A", 255), // Max uint8 length
				Description:               strings.Repeat("B", 255),
			},
			expectedCalls: 1,
			validateResult: func(t *testing.T, calls []RegisterCall) {
				assert.Equal(t, strings.Repeat("A", 255), calls[0].Registration.Name)
				assert.Equal(t, strings.Repeat("B", 255), calls[0].Registration.Description)
			},
		},
		{
			name: "empty server name and description",
			config: Config{
				EnableTrackerRegistration: true,
				Trackers:                  []string{"tracker.example.com:5500"},
				Name:                      "",
				Description:               "",
			},
			expectedCalls: 1,
			validateResult: func(t *testing.T, calls []RegisterCall) {
				assert.Equal(t, "", calls[0].Registration.Name)
				assert.Equal(t, "", calls[0].Registration.Description)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRegistrar := &MockTrackerRegistrar{}

			server, err := NewServer(
				WithConfig(tt.config),
				WithLogger(NewTestLogger()),
				WithTrackerRegistrar(mockRegistrar),
			)
			assert.NoError(t, err)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			done := make(chan struct{})
			go func() {
				defer close(done)
				server.registerWithTrackers(ctx)
			}()

			time.Sleep(50 * time.Millisecond)
			cancel()

			select {
			case <-done:
				// Success
			case <-time.After(1 * time.Second):
				t.Fatal("registerWithTrackers did not exit after context cancellation")
			}

			assert.Equal(t, tt.expectedCalls, len(mockRegistrar.RegisterCalls))
			if tt.validateResult != nil {
				tt.validateResult(t, mockRegistrar.RegisterCalls)
			}
		})
	}
}

func TestServer_CurrentStats(t *testing.T) {
	stats := NewStats()
	stats.Increment(StatCurrentlyConnected)
	stats.Increment(StatDownloadCounter)
	stats.Increment(StatDownloadCounter)

	srv := &Server{Stats: stats}
	result := srv.CurrentStats()

	assert.Equal(t, 1, result.CurrentlyConnected)
	assert.Equal(t, 2, result.DownloadCounter)
	assert.Equal(t, 0, result.UploadsInProgress)
}

func TestServer_Send(t *testing.T) {
	t.Run("enqueues transaction for the target client", func(t *testing.T) {
		client := &ClientConn{
			Connection: &nopCloserRWC{Buffer: &bytes.Buffer{}},
		}
		mockMgr := &MockClientMgr{}
		mockMgr.On("Get", hotline.ClientID(1)).Return(client)

		srv := &Server{ClientMgr: mockMgr}

		tran := NewTransaction(hotline.TranChatMsg, hotline.ClientID(1), hotline.NewField(hotline.FieldData, []byte("hello")))
		srv.Send(tran)

		assert.Len(t, client.sendCh, 1)
		queued := <-client.sendCh
		assert.Equal(t, hotline.TranChatMsg, queued.Type)
		mockMgr.AssertExpectations(t)
	})

	t.Run("drops transaction when client not found", func(t *testing.T) {
		mockMgr := &MockClientMgr{}
		mockMgr.On("Get", hotline.ClientID(99)).Return((*ClientConn)(nil))

		srv := &Server{ClientMgr: mockMgr}

		srv.Send(NewTransaction(hotline.TranChatMsg, hotline.ClientID(99)))

		mockMgr.AssertExpectations(t)
	})
}

func TestServer_SendAll(t *testing.T) {
	peers := []*ClientConn{
		{ID: hotline.ClientID(1)},
		{ID: hotline.ClientID(2)},
		{ID: hotline.ClientID(3)},
	}
	mockMgr := &MockClientMgr{}
	mockMgr.On("List").Return(peers)

	srv := &Server{ClientMgr: mockMgr}

	srv.SendAll(hotline.TranChatMsg, hotline.NewField(hotline.FieldData, []byte("broadcast")))

	// Verify each transaction was queued for its own client
	for _, peer := range peers {
		assert.Len(t, peer.sendCh, 1)

		tran := <-peer.sendCh
		assert.Equal(t, peer.ID, tran.ClientID)
		assert.Equal(t, hotline.TranChatMsg, tran.Type)
	}

	mockMgr.AssertExpectations(t)
}

type nopCloserRWC struct {
	*bytes.Buffer
}

func (n *nopCloserRWC) Close() error { return nil }

func TestServer_NewClientConn(t *testing.T) {
	// The mock has no Add expectation on purpose: NewClientConn must NOT publish the connection
	// to the ClientManager.  Publication happens later in handleNewConnection, once the session
	// state (Account, Version, UserName, Flags) is fully initialized, so that other goroutines
	// never observe a partially initialized client.
	mockMgr := &MockClientMgr{}

	srv := &Server{ClientMgr: mockMgr}

	rwc := &nopCloserRWC{Buffer: &bytes.Buffer{}}

	cc := srv.NewClientConn(rwc, "192.168.1.1:12345")

	assert.NotNil(t, cc)
	assert.Equal(t, "192.168.1.1:12345", cc.RemoteAddr)
	assert.Equal(t, []byte{0, 0}, cc.Icon)
	assert.Equal(t, srv, cc.Server)
	mockMgr.AssertExpectations(t)
}

func TestServer_registerWithAllTrackers(t *testing.T) {
	tests := []struct {
		name                      string
		config                    Config
		expectRegistrationAttempt bool
		expectedTrackerCalls      []string
	}{
		{
			name: "disabled tracker registration",
			config: Config{
				EnableTrackerRegistration: false,
				Trackers:                  []string{"tracker1.example.com:5500"},
			},
			expectRegistrationAttempt: false,
			expectedTrackerCalls:      []string{},
		},
		{
			name: "enabled tracker registration with multiple trackers",
			config: Config{
				EnableTrackerRegistration: true,
				Trackers:                  []string{"tracker1.example.com:5500", "tracker2.example.com:5500:password"},
				Name:                      "Test Server",
				Description:               "Test Description",
			},
			expectRegistrationAttempt: true,
			expectedTrackerCalls:      []string{"tracker1.example.com:5500", "tracker2.example.com:5500:password"},
		},
		{
			name: "enabled tracker registration with empty tracker list",
			config: Config{
				EnableTrackerRegistration: true,
				Trackers:                  []string{},
				Name:                      "Test Server",
				Description:               "Test Description",
			},
			expectRegistrationAttempt: true,
			expectedTrackerCalls:      []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockRegistrar := &MockTrackerRegistrar{}

			server, err := NewServer(
				WithConfig(tt.config),
				WithLogger(NewTestLogger()),
				WithTrackerRegistrar(mockRegistrar),
			)
			assert.NoError(t, err)

			// Call the extracted function directly
			server.registerWithAllTrackers()

			// Verify the expected number of calls
			assert.Equal(t, len(tt.expectedTrackerCalls), len(mockRegistrar.RegisterCalls))

			// Verify each call
			for i, expectedTracker := range tt.expectedTrackerCalls {
				if i < len(mockRegistrar.RegisterCalls) {
					call := mockRegistrar.RegisterCalls[i]
					assert.Equal(t, expectedTracker, call.Tracker)
					assert.Equal(t, tt.config.Name, call.Registration.Name)
					assert.Equal(t, tt.config.Description, call.Registration.Description)
					assert.Equal(t, parseTrackerPassword(expectedTracker), call.Registration.Password)
				}
			}
		})
	}
}

func TestSendBanMessage(t *testing.T) {
	buf := &bytes.Buffer{}
	sendBanMessage(buf, "You are banned")

	assert.Greater(t, buf.Len(), 0)
	assert.Contains(t, buf.String(), "You are banned")
}

// findFreePortPair returns a port p where both p and p+1 are free to listen on, as required by
// ListenAndServe for the Hotline and file transfer listeners.

func TestServer_Serve_returnsOnContextCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := &Server{Logger: NewTestLogger()}

	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, ln) }()

	// Cancel the context and close the listener, as ListenAndServe's watcher goroutine does.
	cancel()
	_ = ln.Close()

	select {
	case err := <-errCh:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after context cancellation")
	}
}

func TestServer_ListenAndServe_returnsOnContextCancel(t *testing.T) {
	srv, err := NewServer(
		WithLogger(NewTestLogger()),
		WithInterface("127.0.0.1"),
		WithPort(findFreePortPair(t)),
	)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe(ctx) }()

	// Give the listeners a moment to start before canceling.
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("ListenAndServe did not return after context cancellation")
	}
}

func TestServer_ListenAndServe_returnsErrorWhenPortUnavailable(t *testing.T) {
	// Occupy a port so ListenAndServe fails to bind to it.
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = blocker.Close() }()

	srv, err := NewServer(
		WithLogger(NewTestLogger()),
		WithInterface("127.0.0.1"),
		WithPort(blocker.Addr().(*net.TCPAddr).Port),
	)
	require.NoError(t, err)

	err = srv.ListenAndServe(context.Background())
	assert.Error(t, err)
	assert.NotErrorIs(t, err, context.Canceled)
}

// TestServer_ListenAndServe_closesActiveConnsOnCancel verifies that shutdown force-closes
// accepted connections rather than only closing the listeners: a client blocked mid-handshake and
// a file transfer connection that never sends its header would otherwise keep their session
// goroutines alive past ListenAndServe's return.
func TestServer_ListenAndServe_closesActiveConnsOnCancel(t *testing.T) {
	port := findFreePortPair(t)
	srv, err := NewServer(
		WithLogger(NewTestLogger()),
		WithInterface("127.0.0.1"),
		WithPort(port),
	)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe(ctx) }()

	// Give the listeners a moment to start.
	time.Sleep(100 * time.Millisecond)

	// A session connection that stalls mid-handshake and a file transfer connection that never
	// sends its 16-byte header: both park their serving goroutines in blocking reads.
	sessionConn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	require.NoError(t, err)
	defer func() { _ = sessionConn.Close() }()

	transferConn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port+1))
	require.NoError(t, err)
	defer func() { _ = transferConn.Close() }()

	// Give the accept loops a moment to hand the connections to their goroutines.
	time.Sleep(100 * time.Millisecond)

	cancel()

	select {
	case err := <-errCh:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("ListenAndServe did not return after context cancellation with active connections")
	}

	// Both connections must have been closed by the server: reads unblock with EOF.
	for _, conn := range []net.Conn{sessionConn, transferConn} {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
		_, err = conn.Read(make([]byte, 1))
		assert.Error(t, err)
		assert.NotErrorIs(t, err, os.ErrDeadlineExceeded)
	}
}

func TestServer_Shutdown_stopsListenAndServe(t *testing.T) {
	srv, err := NewServer(
		WithLogger(NewTestLogger()),
		WithInterface("127.0.0.1"),
		WithPort(findFreePortPair(t)),
	)
	require.NoError(t, err)

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe(context.Background()) }()

	// Give the listeners a moment to start before requesting shutdown.
	time.Sleep(100 * time.Millisecond)
	go srv.Shutdown([]byte("goodbye"))

	select {
	case err := <-errCh:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second): // Shutdown sleeps 3 seconds to flush client queues
		t.Fatal("ListenAndServe did not return after Shutdown")
	}
}

func TestServer_Banner(t *testing.T) {
	srv := &Server{}
	assert.Nil(t, srv.Banner())

	srv.SetBanner([]byte("banner-data"))
	assert.Equal(t, []byte("banner-data"), srv.Banner())

	// Concurrent reads and writes; run with -race.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 100 {
				srv.SetBanner([]byte{byte(i)})
				_ = srv.Banner()
			}
		}()
	}
	wg.Wait()
}

func TestServer_sweepRateLimiters(t *testing.T) {
	srv := &Server{rateLimiters: make(map[string]*rateLimiterEntry)}

	srv.rateLimiters["10.0.0.1"] = &rateLimiterEntry{
		limiter:  rate.NewLimiter(perIPRateLimit, 1),
		lastSeen: time.Now().Add(-rateLimiterTTL - time.Minute), // stale
	}
	srv.rateLimiters["10.0.0.2"] = &rateLimiterEntry{
		limiter:  rate.NewLimiter(perIPRateLimit, 1),
		lastSeen: time.Now(), // fresh
	}

	srv.sweepRateLimiters()

	assert.NotContains(t, srv.rateLimiters, "10.0.0.1", "stale rate limiter should be evicted")
	assert.Contains(t, srv.rateLimiters, "10.0.0.2", "fresh rate limiter should be retained")
}

// Tracker passwords must not reach the logs, including through dial errors that echo the address.
func TestTrackerPasswordsAreNotLogged(t *testing.T) {
	var logs bytes.Buffer
	registrar := &MockTrackerRegistrar{
		RegisterFunc: func(tracker string, _ *hotline.TrackerRegistration) error {
			return fmt.Errorf("failed to dial tracker: dial udp: address %s: too many colons in address", tracker)
		},
	}
	server, err := NewServer(
		WithConfig(Config{
			EnableTrackerRegistration: true,
			Trackers:                  []string{"tracker.example.com:5499:s3cr:et", "open.example.com:5499"},
		}),
		WithLogger(slog.New(slog.NewTextHandler(&logs, nil))),
		WithTrackerRegistrar(registrar),
	)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	server.registerWithTrackers(ctx)

	require.Len(t, registrar.RegisterCalls, 2)
	assert.Equal(t, "s3cr:et", registrar.RegisterCalls[0].Registration.Password, "the password is still sent to the tracker")
	assert.NotContains(t, logs.String(), "s3cr")
	assert.Contains(t, logs.String(), "tracker.example.com:5499:<redacted>")
	assert.Contains(t, logs.String(), "open.example.com:5499")
}

func TestRedactTrackerAddr(t *testing.T) {
	assert.Equal(t, "host:5499", redactTrackerAddr("host:5499"))
	assert.Equal(t, "host:5499:<redacted>", redactTrackerAddr("host:5499:pw"))
	assert.Equal(t, "host:5499:<redacted>", redactTrackerAddr("host:5499:p:w"))
}

// A tracker configured with a password is dialled at its host and port alone: the password
// travels in the registration, not the address.
func TestUDPTrackerRegistrar_trackerWithPassword(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = pc.Close() }()

	tracker := pc.LocalAddr().String() + ":se:cret"
	reg := &hotline.TrackerRegistration{Port: 5500, Name: "Server", Password: parseTrackerPassword(tracker)}
	require.NoError(t, udpTrackerRegistrar{}.Register(tracker, reg))

	require.NoError(t, pc.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 1024)
	n, _, err := pc.ReadFrom(buf)
	require.NoError(t, err)
	want, err := reg.MarshalBinary()
	require.NoError(t, err)
	assert.Equal(t, want, buf[:n])
}

func TestTrackerDialAddr(t *testing.T) {
	assert.Equal(t, "tracker.example.com:5499", trackerDialAddr("tracker.example.com:5499"))
	assert.Equal(t, "tracker.example.com:5499", trackerDialAddr("tracker.example.com:5499:secret"))
	assert.Equal(t, "tracker.example.com:5499", trackerDialAddr("tracker.example.com:5499:se:cret"))
}
