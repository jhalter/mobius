package mobius

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
)

// MessageBoard is the server's message board, the flat news of the original servers.
type MessageBoard interface {
	// Bytes returns the whole board, newest post first, as the caller's own copy.
	Bytes() []byte
	// Post adds a post at the top of the board. post is the whole post as clients are shown it.
	Post(post []byte) error
}

type FlatNews struct {
	data     []byte
	filePath string

	mu sync.Mutex
}

var _ MessageBoard = (*FlatNews)(nil)

func NewFlatNews(path string) (*FlatNews, error) {
	flatNews := &FlatNews{filePath: path}
	if err := flatNews.Reload(); err != nil {
		return nil, fmt.Errorf("reload: %w", err)
	}

	return flatNews, nil
}

func (f *FlatNews) Reload() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	data, err := os.ReadFile(f.filePath)
	if err != nil {
		return err
	}

	// Swap line breaks
	agreement := strings.ReplaceAll(string(data), "\n", "\r")
	agreement = strings.ReplaceAll(agreement, "\r\n", "\r")

	f.data = []byte(agreement)

	return nil
}

// Bytes returns the whole board as the caller's own copy, so that readers at the same time each
// get all of it.
func (f *FlatNews) Bytes() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.data)
}

// Post adds post at the top of the board and saves the board.
func (f *FlatNews) Post(post []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	// Prepend the new post to the existing news posts.
	f.data = slices.Concat(post, f.data)

	tempFilePath := f.filePath + ".tmp"

	if err := os.WriteFile(tempFilePath, f.data, 0644); err != nil {
		return fmt.Errorf("write to temporary file: %v", err)
	}

	// Atomically rename the temporary file to the final file path.
	if err := os.Rename(tempFilePath, f.filePath); err != nil {
		return fmt.Errorf("rename temporary file to final file: %v", err)
	}

	return nil
}
