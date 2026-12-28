package mobius

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewFlatNews(t *testing.T) {
	tests := []struct {
		name       string
		setupFile  func(string) error
		filePath   string
		wantErr    bool
		wantErrMsg string
	}{
		{
			name: "valid file with content",
			setupFile: func(path string) error {
				return os.WriteFile(path, []byte("test news content\nwith newlines"), 0644)
			},
			filePath: "test_news.txt",
			wantErr:  false,
		},
		{
			name: "valid empty file",
			setupFile: func(path string) error {
				return os.WriteFile(path, []byte(""), 0644)
			},
			filePath: "empty_news.txt",
			wantErr:  false,
		},
		{
			name:       "nonexistent file",
			setupFile:  func(path string) error { return nil },
			filePath:   "nonexistent.txt",
			wantErr:    true,
			wantErrMsg: "reload:",
		},
		{
			name: "file with mixed line endings",
			setupFile: func(path string) error {
				return os.WriteFile(path, []byte("line1\nline2\r\nline3\r"), 0644)
			},
			filePath: "mixed_endings.txt",
			wantErr:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := t.TempDir()
			fullPath := filepath.Join(tempDir, tt.filePath)

			if err := tt.setupFile(fullPath); err != nil {
				t.Fatalf("Failed to setup test file: %v", err)
			}

			flatNews, err := NewFlatNews(fullPath)

			if tt.wantErr {
				if err == nil {
					t.Error("Expected error but got none")
				} else if tt.wantErrMsg != "" && !containsSubstring(err.Error(), tt.wantErrMsg) {
					t.Errorf("Expected error to contain %q, got %q", tt.wantErrMsg, err.Error())
				}
				return
			}

			if err != nil {
				t.Errorf("Unexpected error: %v", err)
				return
			}

			if flatNews == nil {
				t.Error("Expected FlatNews instance but got nil")
				return
			}

			if flatNews.filePath != fullPath {
				t.Errorf("Expected filePath %q, got %q", fullPath, flatNews.filePath)
			}
		})
	}
}

func TestFlatNews_Reload(t *testing.T) {
	tests := []struct {
		name        string
		initialData string
		newData     string
		expectData  string
		wantErr     bool
		deleteFile  bool
	}{
		{
			name:        "reload with new content",
			initialData: "initial content",
			newData:     "new content\nwith newlines",
			expectData:  "new content\rwith newlines",
			wantErr:     false,
		},
		{
			name:        "reload with empty content",
			initialData: "some content",
			newData:     "",
			expectData:  "",
			wantErr:     false,
		},
		{
			name:        "reload with mixed line endings",
			initialData: "old",
			newData:     "line1\nline2\r\nline3\r",
			expectData:  "line1\rline2\rline3\r",
			wantErr:     false,
		},
		{
			name:        "reload after file deletion",
			initialData: "content",
			newData:     "",
			expectData:  "",
			wantErr:     true,
			deleteFile:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := t.TempDir()
			filePath := filepath.Join(tempDir, "test.txt")

			if err := os.WriteFile(filePath, []byte(tt.initialData), 0644); err != nil {
				t.Fatalf("Failed to create initial file: %v", err)
			}

			flatNews, err := NewFlatNews(filePath)
			if err != nil {
				t.Fatalf("Failed to create FlatNews: %v", err)
			}

			if tt.deleteFile {
				if err := os.Remove(filePath); err != nil {
					t.Fatalf("Failed to delete file: %v", err)
				}
			} else {
				if err := os.WriteFile(filePath, []byte(tt.newData), 0644); err != nil {
					t.Fatalf("Failed to write new data: %v", err)
				}
			}

			err = flatNews.Reload()

			if tt.wantErr {
				if err == nil {
					t.Error("Expected error but got none")
				}
				return
			}

			if err != nil {
				t.Errorf("Unexpected error: %v", err)
				return
			}

			if string(flatNews.data) != tt.expectData {
				t.Errorf("Expected data %q, got %q", tt.expectData, string(flatNews.data))
			}
		})
	}
}

// The board is given whole, and as the caller's own copy.
func TestFlatNews_Bytes(t *testing.T) {
	for name, tt := range map[string]struct{ fileContent, want string }{
		"line feeds become carriage returns": {"test content\nwith newlines", "test content\rwith newlines"},
		"CRLF preserves blank lines":         {"one\r\ntwo\r\n\r\nthree", "one\rtwo\r\rthree"},
		"an empty board":                     {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			filePath := filepath.Join(t.TempDir(), "test.txt")
			if err := os.WriteFile(filePath, []byte(tt.fileContent), 0644); err != nil {
				t.Fatalf("Failed to create test file: %v", err)
			}
			flatNews, err := NewFlatNews(filePath)
			if err != nil {
				t.Fatalf("Failed to create FlatNews: %v", err)
			}

			got := flatNews.Bytes()
			if string(got) != tt.want {
				t.Errorf("expected %q, got %q", tt.want, got)
			}
			if len(got) > 0 {
				got[0] = 'X'
				if again := flatNews.Bytes(); string(again) != tt.want {
					t.Errorf("a change to the copy reached the board: %q", again)
				}
			}
		})
	}
}

// Readers at the same time each get the whole board, whatever is posted meanwhile.
func TestFlatNews_BytesFromManyReadersAtOnce(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "test.txt")
	board := strings.Repeat("0123456789", 20000) // longer than one read of it would take
	if err := os.WriteFile(filePath, []byte(board), 0644); err != nil {
		t.Fatalf("Failed to create test file: %v", err)
	}
	flatNews, err := NewFlatNews(filePath)
	if err != nil {
		t.Fatalf("Failed to create FlatNews: %v", err)
	}

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if got := string(flatNews.Bytes()); !strings.HasSuffix(got, board) {
				t.Errorf("a reader got %d bytes that do not end with the board's %d", len(got), len(board))
			}
		})
	}
	wg.Go(func() {
		if err := flatNews.Post([]byte("post\r")); err != nil {
			t.Errorf("post: %v", err)
		}
	})
	wg.Wait()
}

func TestFlatNews_Post(t *testing.T) {
	tests := []struct {
		name         string
		initialData  string
		writeData    string
		expectedData string
		wantErr      bool
	}{
		{
			name:         "write to empty file",
			initialData:  "",
			writeData:    "new content",
			expectedData: "new content",
			wantErr:      false,
		},
		{
			name:         "prepend to existing content",
			initialData:  "existing",
			writeData:    "new ",
			expectedData: "new existing",
			wantErr:      false,
		},
		{
			name:         "write empty data",
			initialData:  "content",
			writeData:    "",
			expectedData: "content",
			wantErr:      false,
		},
		{
			name:         "write binary data",
			initialData:  "text",
			writeData:    "\x00\x01\x02",
			expectedData: "\x00\x01\x02text",
			wantErr:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := t.TempDir()
			filePath := filepath.Join(tempDir, "test.txt")

			if err := os.WriteFile(filePath, []byte(tt.initialData), 0644); err != nil {
				t.Fatalf("Failed to create initial file: %v", err)
			}

			flatNews, err := NewFlatNews(filePath)
			if err != nil {
				t.Fatalf("Failed to create FlatNews: %v", err)
			}

			err = flatNews.Post([]byte(tt.writeData))

			if tt.wantErr {
				if err == nil {
					t.Error("Expected error but got none")
				}
				return
			}

			if err != nil {
				t.Errorf("Unexpected error: %v", err)
				return
			}

			if string(flatNews.data) != tt.expectedData {
				t.Errorf("Expected data %q, got %q", tt.expectedData, string(flatNews.data))
			}

			fileData, err := os.ReadFile(filePath)
			if err != nil {
				t.Errorf("Failed to read file: %v", err)
				return
			}

			if string(fileData) != tt.expectedData {
				t.Errorf("Expected file data %q, got %q", tt.expectedData, string(fileData))
			}
		})
	}
}

func TestFlatNews_FailedPost(t *testing.T) {
	for _, tt := range []struct{ name, suffix string }{
		{"write temporary file", ".tmp"},
		{"rename temporary file", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "MessageBoard.txt")
			require.NoError(t, os.WriteFile(path, []byte("old"), 0644))
			board, err := NewFlatNews(path)
			require.NoError(t, err)

			// A directory blocks either the write or the rename, even as root.
			if tt.suffix == "" {
				require.NoError(t, os.Remove(path))
			}
			require.NoError(t, os.Mkdir(path+tt.suffix, 0755))
			require.Error(t, board.Post([]byte("failed\r")))
			require.Equal(t, "old", string(board.Bytes()))

			require.NoError(t, os.Remove(path+tt.suffix))
			require.NoError(t, board.Post([]byte("new\r")))
			saved, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, "new\rold", string(saved))
		})
	}
}

func TestFlatNews_ConcurrentOperations(t *testing.T) {
	tempDir := t.TempDir()
	filePath := filepath.Join(tempDir, "concurrent_test.txt")

	if err := os.WriteFile(filePath, []byte("initial content"), 0644); err != nil {
		t.Fatalf("Failed to create test file: %v", err)
	}

	flatNews, err := NewFlatNews(filePath)
	if err != nil {
		t.Fatalf("Failed to create FlatNews: %v", err)
	}

	var wg sync.WaitGroup
	errors := make(chan error, 10)

	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()

			if len(flatNews.Bytes()) == 0 {
				errors <- fmt.Errorf("read goroutine %d: an empty board", id)
			}
		}(i)
	}

	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()

			if err := flatNews.Reload(); err != nil {
				errors <- fmt.Errorf("reload goroutine %d: %w", id, err)
			}
		}(i)
	}

	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()

			data := fmt.Sprintf("data%d", id)
			if err := flatNews.Post([]byte(data)); err != nil {
				errors <- fmt.Errorf("write goroutine %d: %w", id, err)
			}
		}(i)
	}

	wg.Wait()
	close(errors)

	for err := range errors {
		t.Errorf("Concurrent operation error: %v", err)
	}
}

func containsSubstring(s, substr string) bool {
	return len(s) >= len(substr) &&
		(len(substr) == 0 ||
			strings.Contains(s, substr))
}
