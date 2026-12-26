package mobius

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const agreementFile = "Agreement.txt"

type Agreement struct {
	data        []byte
	filePath    string
	lineEndings string

	mu         sync.RWMutex
	readOffset int // Internal offset to track read progress
}

func NewAgreement(path, lineEndings string) (*Agreement, error) {
	data, err := os.ReadFile(filepath.Join(path, agreementFile))
	if err != nil {
		return &Agreement{}, fmt.Errorf("read file: %w", err)
	}

	agreement := swapLineBreaks(string(data), lineEndings)

	return &Agreement{
		data:        []byte(agreement),
		filePath:    filepath.Join(path, agreementFile),
		lineEndings: lineEndings,
	}, nil
}

func (a *Agreement) Reload() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	data, err := os.ReadFile(a.filePath)
	if err != nil {
		return fmt.Errorf("read file: %w", err)
	}

	agreement := swapLineBreaks(string(data), a.lineEndings)

	a.data = []byte(agreement)

	return nil
}

// It returns the number of bytes read and any error encountered.
func (a *Agreement) Read(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	return readFrom(p, &a.readOffset, a.data)
}

func (a *Agreement) Seek(offset int64, _ int) (int64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.readOffset = int(offset)

	return 0, nil
}

// AgreementBytes returns a private copy of the agreement text. Unlike Seek+Read it touches no
// shared read offset, so concurrent logins can each obtain the agreement without racing.
func (a *Agreement) AgreementBytes() []byte {
	a.mu.RLock()
	defer a.mu.RUnlock()

	out := make([]byte, len(a.data))
	copy(out, a.data)
	return out
}

// swapLineBreaks gives every line of text the line ending the clients expect.
// A CR LF pair is one line break, as it is to the original servers, so it is
// taken as a whole before a line feed on its own.
func swapLineBreaks(text, lineEndings string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.ReplaceAll(text, "\n", lineEndings)
}
