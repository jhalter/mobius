package mobius

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path"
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
	accounts   map[string]Account
	accountDir string

	mu sync.Mutex
}

// NewYAMLAccountManager creates a new YAML-based account manager that loads existing
// accounts from .yaml files in the specified directory. It also performs migration
// from old access flag format to new AccessBitmap format when needed.
func NewYAMLAccountManager(accountDir string) (*YAMLAccountManager, error) {
	accountMgr := YAMLAccountManager{
		accountDir: accountDir,
		accounts:   make(map[string]Account),
	}

	matches, err := filepath.Glob(path.Join(accountDir, "*.yaml"))
	if err != nil {
		return nil, fmt.Errorf("list account files: %w", err)
	}

	if len(matches) == 0 {
		return nil, fmt.Errorf("no accounts found in directory: %s", accountDir)
	}

	for _, filePath := range matches {
		var account Account
		fileContents, err := os.ReadFile(filePath)
		if err != nil {
			return nil, fmt.Errorf("read file: %v", err)
		}

		if err := yaml.Unmarshal(fileContents, &account); err != nil {
			return nil, fmt.Errorf("unmarshal: %v", err)
		}

		if account.Login == "" {
			return nil, fmt.Errorf("%s: %w (missing Login)", filePath, ErrInvalidLogin)
		}

		// Check the account file contents for a field name that only appears in the new AccessBitmap flag format.
		// If not present, re-save the file to migrate it from the old array of ints format to new bool flag format.
		accountMgr.accounts[account.Login] = account

		if !strings.Contains(string(fileContents), "    DownloadFile:") {
			if err := accountMgr.Update(account, account.Login); err != nil {
				return nil, fmt.Errorf("migrate account to new access flag format: %v", err)
			}
		}
	}

	return &accountMgr, nil
}

// accountFile returns the YAML file for login inside the account directory. Logins accepted
// before ValidateLogin existed are cleaned rather than rejected, so existing accounts keep
// working, but a name that would still leave the directory is refused.
//
// The original clients send a login in the Macintosh's text encoding, so one with an accented
// letter is not UTF-8, which macOS refuses in a file name. Such a login is read as Mac Roman for
// the name of its file; the login itself is kept as it was sent.
func (am *YAMLAccountManager) accountFile(login string) (string, error) {
	if !utf8.ValidString(login) {
		decoded, err := charmap.Macintosh.NewDecoder().String(login)
		if err != nil {
			return "", ErrInvalidLogin
		}
		login = decoded
	}
	name := strings.TrimPrefix(path.Join("/", login), "/") + ".yaml"
	if strings.ContainsAny(name, `/\`) || !filepath.IsLocal(name) {
		return "", ErrInvalidLogin
	}
	return filepath.Join(am.accountDir, name), nil
}

// loginInUse reports whether another account already uses login, ignoring case: on
// case-insensitive file systems both logins would name the same file.
func (am *YAMLAccountManager) loginInUse(login, except string) bool {
	for existing := range am.accounts {
		if existing != except && strings.EqualFold(existing, login) {
			return true
		}
	}
	return false
}

// find returns the login an account is kept under for a login a client names. The original
// servers find an account whatever the case of the login: ADMIN logs in to admin. The exact
// spelling wins, for accounts made before logins that differ only in case were refused.
func (am *YAMLAccountManager) find(login string) (string, bool) {
	if _, ok := am.accounts[login]; ok {
		return login, true
	}
	for existing := range am.accounts {
		if strings.EqualFold(existing, login) {
			return existing, true
		}
	}
	return "", false
}

// Create adds a new account by writing it to a YAML file and updating the in-memory cache.
// Returns an error if an account with the same login already exists.
func (am *YAMLAccountManager) Create(account Account) error {
	am.mu.Lock()
	defer am.mu.Unlock()

	if err := ValidateLogin(account.Login); err != nil {
		return err
	}
	if am.loginInUse(account.Login, "") {
		return ErrAccountExists
	}
	accountPath, err := am.accountFile(account.Login)
	if err != nil {
		return err
	}

	if err := writeAccountFile(account, "", accountPath); err != nil {
		return err
	}

	am.accounts[account.Login] = account

	return nil
}

// Update modifies an existing account with new data and optionally renames it.
// If newLogin differs from account.Login, the account file is renamed accordingly. A rename
// never replaces another account, including one whose login differs only in case.
func (am *YAMLAccountManager) Update(account Account, newLogin string) error {
	am.mu.Lock()
	defer am.mu.Unlock()

	// Refuse to recreate an account that was deleted after the caller read it.
	stored, ok := am.find(account.Login)
	if !ok {
		return ErrAccountNotFound
	}
	account.Login = stored

	oldPath, err := am.accountFile(account.Login)
	if err != nil {
		return err
	}
	newPath := oldPath

	// If the login has changed, rename the account file.
	if account.Login != newLogin {
		if err := ValidateLogin(newLogin); err != nil {
			return err
		}
		if am.loginInUse(newLogin, account.Login) {
			return ErrAccountExists
		}
		if newPath, err = am.accountFile(newLogin); err != nil {
			return err
		}
		account.Login = newLogin
	}

	if err := writeAccountFile(account, oldPath, newPath); err != nil {
		return err
	}

	delete(am.accounts, stored)
	am.accounts[account.Login] = account
	return nil
}

// writeAccountFile stages a complete account beside its destination. A crash during
// the write can only leave a .tmp file, which the account loader ignores.
// An empty oldPath means the destination must be created exclusively.
func writeAccountFile(account Account, oldPath, newPath string) error {
	data, err := yaml.Marshal(account)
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
		// Link publishes the finished file without overwriting an uncached account.
		if err := os.Link(tmp, newPath); err != nil {
			if errors.Is(err, os.ErrExist) {
				return ErrAccountExists
			}
			return fmt.Errorf("create account file: %w", err)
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

	stored, ok := am.find(login)
	if !ok {
		return nil
	}
	account := am.accounts[stored]

	return &account
}

// List returns all accounts from the in-memory cache, ordered by login as a Macintosh volume
// orders the original servers' account files, so that the list is the same every time.
func (am *YAMLAccountManager) List() []Account {
	am.mu.Lock()
	defer am.mu.Unlock()

	var accounts []Account
	for _, account := range am.accounts {
		accounts = append(accounts, account)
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

	login, ok := am.find(login)
	if !ok {
		return ErrAccountNotFound
	}
	accountPath, err := am.accountFile(login)
	if err != nil {
		return err
	}

	if err := os.Remove(accountPath); err != nil {
		return fmt.Errorf("delete account file: %v", err)
	}

	delete(am.accounts, login)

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
