package mobius

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"

	"gopkg.in/yaml.v3"
)

// maxLoginLength bounds a login so its account file name stays well within file system limits.
const maxLoginLength = 128

var (
	// ErrInvalidLogin indicates a login that cannot safely name an account file.
	ErrInvalidLogin = errors.New("invalid account login")
	// ErrAccountExists indicates that the login, compared case-insensitively, is already in use.
	ErrAccountExists = errors.New("account already exists")
	// ErrAccountNotFound indicates an update or delete of an account that does not exist.
	ErrAccountNotFound = errors.New("account not found")
)

// ValidateLogin reports whether login may be used for a new or renamed account. A login names
// the account's YAML file, so it must be a single path component on every platform.
func ValidateLogin(login string) error {
	switch {
	case login == "", login == ".", login == "..":
		return ErrInvalidLogin
	case len(login) > maxLoginLength:
		return ErrInvalidLogin
	case strings.ContainsAny(login, `/\:`):
		return ErrInvalidLogin
	case strings.TrimSpace(login) != login:
		return ErrInvalidLogin
	case strings.ContainsFunc(login, unicode.IsControl):
		return ErrInvalidLogin
	}
	return nil
}

// YAMLAccountManager implements AccountManager interface using YAML files for persistence.
// It maintains an in-memory cache of accounts and synchronizes with YAML files on disk.
type YAMLAccountManager struct {
	accounts   map[string]storedAccount // indexed by loginKey
	accountDir string

	mu sync.Mutex
}

// Keep the actual source path. A legacy file need not be named after its Login.
type storedAccount struct {
	Account
	path string
}

func emptyAccountManager(dir string) *YAMLAccountManager {
	return &YAMLAccountManager{accountDir: dir, accounts: make(map[string]storedAccount)}
}

// NewYAMLAccountManager creates a new YAML-based account manager that loads existing
// accounts from .yaml files in the specified directory. It also performs migration
// from old access flag format to new AccessBitmap format when needed.
func NewYAMLAccountManager(accountDir string) (*YAMLAccountManager, error) {
	am := emptyAccountManager(accountDir)
	entries, err := os.ReadDir(accountDir)
	if err != nil {
		return nil, fmt.Errorf("list account files: %w", err)
	}

	var migrations []storedAccount
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		filePath := filepath.Join(accountDir, entry.Name())
		var account Account
		fileContents, err := os.ReadFile(filePath)
		if err != nil {
			return nil, fmt.Errorf("read account: %w", err)
		}
		if isAppleDouble(entry.Name(), fileContents) {
			continue
		}

		if err := yaml.Unmarshal(fileContents, &account); err != nil {
			return nil, fmt.Errorf("unmarshal %s: %w", filePath, err)
		}

		if account.Login == "" {
			return nil, fmt.Errorf("%s: %w (missing Login)", filePath, ErrInvalidLogin)
		}

		key := loginKey(account.Login)
		if other, ok := am.accounts[key]; ok {
			return nil, fmt.Errorf("%w: conflicting logins %q in %s and %q in %s (logins must be unique regardless of case)",
				ErrAccountExists, other.Login, other.path, account.Login, filePath)
		}

		stored := storedAccount{account, filePath}
		am.accounts[key] = stored
		if !strings.Contains(string(fileContents), "    DownloadFile:") {
			migrations = append(migrations, stored)
		}
	}
	if len(am.accounts) == 0 {
		return nil, fmt.Errorf("no accounts found in directory: %s", accountDir)
	}

	// Validate the entire directory before rewriting any old access bitmaps.
	for _, stored := range migrations {
		if err := writeAccountFile(stored.Account, stored.path, stored.path); err != nil {
			return nil, fmt.Errorf("migrate account %s to new access flag format: %w", stored.path, err)
		}
	}
	return am, nil
}

// appleDoubleMagic begins an AppleDouble file.
var appleDoubleMagic = []byte{0x00, 0x05, 0x16, 0x07}

// isAppleDouble reports whether a file is one that macOS keeps beside another to hold what the
// volume cannot: on exFAT and FAT every account file gets one, named "._" and the name of the
// account file. It is no account. An account whose login begins with "._" has a file of such a
// name too, so the contents are checked as well.
func isAppleDouble(name string, contents []byte) bool {
	return strings.HasPrefix(name, "._") && bytes.HasPrefix(contents, appleDoubleMagic)
}

// Original clients send Mac Roman. Decode non-UTF-8 logins for comparison and
// filenames, keeping the original bytes in Account.Login for replies and YAML.
func loginText(login string) string {
	if utf8.ValidString(login) {
		return login
	}
	var b strings.Builder
	for i := 0; i < len(login); i++ {
		b.WriteRune(charmap.Macintosh.DecodeByte(login[i]))
	}
	return b.String()
}

// loginKey uses the same case equivalence as strings.EqualFold. SimpleFold
// cycles through equivalent runes in increasing order, wrapping to the smallest.
func loginKey(login string) string {
	return strings.Map(func(r rune) rune {
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				return next
			}
			r = next
		}
	}, loginText(login))
}

// accountFile returns the destination for a new or renamed account.
func (am *YAMLAccountManager) accountFile(login string) (string, error) {
	if err := ValidateLogin(login); err != nil {
		return "", err
	}
	name := loginText(login) + ".yaml"
	if !filepath.IsLocal(name) {
		return "", ErrInvalidLogin
	}
	return filepath.Join(am.accountDir, name), nil
}

// Create adds a new account by writing it to a YAML file and updating the in-memory cache.
// Returns an error if an account with the same login already exists.
func (am *YAMLAccountManager) Create(account Account) error {
	am.mu.Lock()
	defer am.mu.Unlock()

	accountPath, err := am.accountFile(account.Login)
	if err != nil {
		return err
	}
	key := loginKey(account.Login)
	if _, exists := am.accounts[key]; exists {
		return ErrAccountExists
	}

	if err := writeAccountFile(account, "", accountPath); err != nil {
		return err
	}

	am.accounts[key] = storedAccount{account, accountPath}

	return nil
}

// Update modifies an existing account with new data and optionally renames it.
// If newLogin differs from account.Login, the account file is renamed accordingly. A rename
// never replaces another account, including one whose login differs only in case.
func (am *YAMLAccountManager) Update(account Account, newLogin string) error {
	am.mu.Lock()
	defer am.mu.Unlock()

	// Refuse to recreate an account that was deleted after the caller read it.
	oldKey := loginKey(account.Login)
	stored, ok := am.accounts[oldKey]
	if !ok {
		return ErrAccountNotFound
	}

	// Only a change between the supplied old and new logins requests a rename.
	// An edit may have addressed the account under a different spelling.
	newKey, newPath := oldKey, stored.path
	if newLogin == account.Login {
		account.Login = stored.Login
	} else {
		var err error
		newPath, err = am.accountFile(newLogin)
		if err != nil {
			return err
		}
		newKey = loginKey(newLogin)
		if _, exists := am.accounts[newKey]; exists && newKey != oldKey {
			return ErrAccountExists
		}
		account.Login = newLogin
	}

	if err := writeAccountFile(account, stored.path, newPath); err != nil {
		return err
	}

	delete(am.accounts, oldKey)
	am.accounts[newKey] = storedAccount{account, newPath}
	return nil
}

// writeAccountFile stages a complete account beside its destination. A crash during
// the write can only leave a .tmp file, which the account loader ignores; what one can leave
// while the staged file is put in place is described in publishAccountFile.
// An empty oldPath means the destination must be created exclusively.
func writeAccountFile(account Account, oldPath, newPath string) error {
	data, err := marshalYAML(account)
	if err != nil {
		return fmt.Errorf("marshal account to YAML: %w", err)
	}

	mode := os.FileMode(0644)
	if oldPath != "" {
		info, err := os.Stat(oldPath)
		if err == nil {
			mode = info.Mode().Perm()
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("stat account file: %w", err)
		}
	}

	tmp := filepath.Join(filepath.Dir(newPath), ".account-"+rand.Text()+".tmp")
	file, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return fmt.Errorf("create temporary account file: %w", err)
	}
	defer func() { _ = os.Remove(tmp) }()

	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("write account file: %w", err)
	}

	return publishAccountFile(tmp, oldPath, newPath)
}

func publishAccountFile(tmp, oldPath, newPath string) error {
	if oldPath == "" {
		// Taking the name with an exclusive create keeps an uncached account from being
		// overwritten, and the finished file then replaces the empty one in one step. A hard
		// link would do both at once, but not every file system has them: exFAT and FAT do not.
		// A crash between the two steps leaves the empty file, which the loader refuses at the
		// next start, naming it, until it is removed.
		placeholder, err := os.OpenFile(newPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				return ErrAccountExists
			}
			return fmt.Errorf("create account file: %w", err)
		}
		_ = placeholder.Close() // nothing was written to it
		if err := os.Rename(tmp, newPath); err != nil {
			return errors.Join(fmt.Errorf("create account file: %w", err), os.Remove(newPath))
		}
		return nil
	}

	if oldPath != newPath {
		// A case-only rename on a case-insensitive file system resolves to the same file.
		if newInfo, err := os.Stat(newPath); err == nil {
			oldInfo, err := os.Stat(oldPath)
			if err != nil || !os.SameFile(oldInfo, newInfo) {
				return ErrAccountExists
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("check account file: %w", err)
		}

		// Move the intact original first so a crash cannot leave two active logins.
		if err := os.Rename(oldPath, newPath); err != nil {
			return fmt.Errorf("rename account file: %w", err)
		}
	}
	if err := os.Rename(tmp, newPath); err != nil {
		if oldPath != newPath {
			err = errors.Join(err, os.Rename(newPath, oldPath))
		}
		return fmt.Errorf("replace account file: %w", err)
	}
	return nil
}

// Get retrieves an account by login from the in-memory cache, whatever the case of the login.
// The account returned has the login it is kept under. Returns nil if the account is not found.
func (am *YAMLAccountManager) Get(login string) *Account {
	am.mu.Lock()
	defer am.mu.Unlock()

	stored, ok := am.accounts[loginKey(login)]
	if !ok {
		return nil
	}
	return &stored.Account
}

// List returns all accounts from the in-memory cache, ordered by login as a Macintosh volume
// orders the original servers' account files, so that the list is the same every time.
func (am *YAMLAccountManager) List() []Account {
	am.mu.Lock()
	defer am.mu.Unlock()

	var accounts []Account
	for _, stored := range am.accounts {
		accounts = append(accounts, stored.Account)
	}
	slices.SortFunc(accounts, func(a, b Account) int {
		if c := strings.Compare(strings.ToLower(a.Login), strings.ToLower(b.Login)); c != 0 {
			return c
		}
		return strings.Compare(a.Login, b.Login)
	})

	return accounts
}

// Delete removes an account by deleting its YAML file and removing it from the cache.
func (am *YAMLAccountManager) Delete(login string) error {
	am.mu.Lock()
	defer am.mu.Unlock()

	key := loginKey(login)
	stored, ok := am.accounts[key]
	if !ok {
		return ErrAccountNotFound
	}
	if err := os.Remove(stored.path); err != nil {
		return fmt.Errorf("delete account file: %w", err)
	}

	delete(am.accounts, key)

	return nil
}

// AccountManager provides an interface for managing user accounts,
// including creation, retrieval, updates, and deletion operations.
type AccountManager interface {
	Create(account Account) error
	Update(account Account, newLogin string) error
	Get(login string) *Account
	List() []Account
	Delete(login string) error
}
