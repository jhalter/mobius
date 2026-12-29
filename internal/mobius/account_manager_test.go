package mobius

import (
	"io"
	"os"
	"path"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// copyTestFiles copies the test accounts to dstDir.
func copyTestFiles(t *testing.T, dstDir string) {
	files := []string{"admin.yaml", "guest.yaml", "user-with-old-access-format.yaml"}

	for _, file := range files {
		srcPath := path.Join("test/config/Users", file)
		dstPath := path.Join(dstDir, file)

		data, err := os.ReadFile(srcPath)
		require.NoError(t, err, "Failed to read %s", srcPath)

		err = os.WriteFile(dstPath, data, 0644)
		require.NoError(t, err, "Failed to write %s", dstPath)
	}
}

func TestNewYAMLAccountManager(t *testing.T) {
	t.Run("loads accounts from a directory", func(t *testing.T) {
		// Create temporary directory and copy test files
		tempDir := t.TempDir()
		copyTestFiles(t, tempDir)

		// Use temp directory instead of original test directory
		got, err := NewYAMLAccountManager(tempDir)
		require.NoError(t, err)

		assert.Equal(t,
			&Account{
				Name:     "admin",
				Login:    "admin",
				Password: "$2a$04$2itGEYx8C1N5bsfRSoC9JuonS3I4YfnyVPZHLSwp7kEInRX0yoB.a",
				Access:   hotline.AccessBitmap{0xff, 0xff, 0xef, 0xff, 0xff, 0x80, 0x00, 0x00},
			},
			got.Get("admin"),
		)

		assert.Equal(t,
			&Account{
				Login:    "guest",
				Name:     "guest",
				Password: "$2a$04$6Yq/TIlgjSD.FbARwtYs9ODnkHawonu1TJ5W2jJKfhnHwBIQTk./y",
				Access:   hotline.AccessBitmap{0x60, 0x70, 0x0c, 0x20, 0x03, 0x80, 0x00, 0x00},
			},
			got.Get("guest"),
		)

		assert.Equal(t,
			&Account{
				Login:    "test-user",
				Name:     "Test User Name",
				Password: "$2a$04$9P/jgLn1fR9TjSoWL.rKxuN6g.1TSpf2o6Hw.aaRuBwrWIJNwsKkS",
				Access:   hotline.AccessBitmap{0x7d, 0xf0, 0x0c, 0xef, 0xab, 0x80, 0x00, 0x00},
			},
			got.Get("test-user"),
		)
	})
}

func TestNewYAMLAccountManager_RejectsConflictsBeforeMigration(t *testing.T) {
	for _, login := range []string{"bob", "Bob"} {
		t.Run(login, func(t *testing.T) {
			dir := t.TempDir()
			// Use distinct filenames even on filesystems that ignore case.
			files := map[string]string{
				"Alice.yaml": "Login: Alice\n",
				"Bob.yaml":   "Login: Bob\n",
				"other.yaml": "Login: " + login + "\n",
			}
			for name, contents := range files {
				require.NoError(t, os.WriteFile(path.Join(dir, name), []byte(contents), 0600))
			}

			_, err := NewYAMLAccountManager(dir)
			require.ErrorIs(t, err, ErrAccountExists)
			assert.ErrorContains(t, err, "Bob.yaml")
			assert.ErrorContains(t, err, "other.yaml")
			assert.ErrorContains(t, err, `"Bob"`)
			assert.ErrorContains(t, err, `"`+login+`"`)
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Len(t, entries, len(files))
			for name, contents := range files {
				data, err := os.ReadFile(path.Join(dir, name))
				require.NoError(t, err)
				assert.Equal(t, contents, string(data))
			}
		})
	}
}

func TestYAMLAccountManager_PreservesRelativeFileRoot(t *testing.T) {
	tempDir := t.TempDir()
	copyTestFiles(t, tempDir)

	accountMgr, err := NewYAMLAccountManager(tempDir)
	require.NoError(t, err)

	account := accountMgr.Get("guest")
	require.NotNil(t, account)
	account.FileRoot = "Files/guest"
	require.NoError(t, accountMgr.Update(*account, account.Login))

	reloadedAccountMgr, err := NewYAMLAccountManager(tempDir)
	require.NoError(t, err)
	require.NotNil(t, reloadedAccountMgr.Get("guest"))
	assert.Equal(t, "Files/guest", reloadedAccountMgr.Get("guest").FileRoot)
}

func TestYAMLAccountManager_Delete(t *testing.T) {
	t.Run("successful deletions", func(t *testing.T) {
		type args struct {
			login string
		}
		tests := []struct {
			name string
			args args
		}{
			{
				name: "deletes existing guest account",
				args: args{
					login: "guest",
				},
			},
			{
				name: "deletes existing admin account",
				args: args{
					login: "admin",
				},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				// Create temporary directory and copy test files
				tempDir := t.TempDir()
				copyTestFiles(t, tempDir)

				accountMgr, err := NewYAMLAccountManager(tempDir)
				require.NoError(t, err)

				// Get initial state
				initialAccounts := accountMgr.List()
				initialCount := len(initialAccounts)

				// Verify account exists before deletion
				account := accountMgr.Get(tt.args.login)
				require.NotNilf(t, account, "Account %s should exist before deletion", tt.args.login)

				// Perform deletion
				err = accountMgr.Delete(tt.args.login)
				assert.NoErrorf(t, err, "Delete(%v)", tt.args.login)

				// Verify account no longer exists in memory
				account = accountMgr.Get(tt.args.login)
				assert.Nilf(t, account, "Delete(%v)", tt.args.login)

				// Verify file was deleted
				filePath := path.Join(tempDir, tt.args.login+".yaml")
				_, fileErr := os.Stat(filePath)
				assert.Truef(t, os.IsNotExist(fileErr), "Delete(%v) - file should be deleted", tt.args.login)

				// Verify list count decreased
				updatedAccounts := accountMgr.List()
				expectedCount := initialCount - 1
				assert.Equalf(t, expectedCount, len(updatedAccounts), "Delete(%v)", tt.args.login)

				// Verify deleted account is not in the list
				for _, account := range updatedAccounts {
					assert.NotEqualf(t, tt.args.login, account.Login, "Delete(%v)", tt.args.login)
				}
			})
		}
	})

	t.Run("error cases", func(t *testing.T) {
		type args struct {
			login string
		}
		tests := []struct {
			name string
			args args
		}{
			{
				name: "returns error when deleting non-existent account",
				args: args{
					login: "nonexistent",
				},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				// Create temporary directory and copy test files
				tempDir := t.TempDir()
				copyTestFiles(t, tempDir)

				accountMgr, err := NewYAMLAccountManager(tempDir)
				require.NoError(t, err)

				// Perform deletion
				err = accountMgr.Delete(tt.args.login)
				assert.Errorf(t, err, "Delete(%v)", tt.args.login)
			})
		}
	})
}

func TestYAMLAccountManager_Create(t *testing.T) {
	t.Run("successful creation", func(t *testing.T) {
		type args struct {
			account Account
		}
		tests := []struct {
			name string
			args args
		}{
			{
				name: "creates new account with valid data",
				args: args{
					account: Account{
						Login:    "newuser",
						Name:     "New User",
						Password: "hashedpassword",
						Access:   hotline.AccessBitmap{0x60, 0x70, 0x0c, 0x20, 0x03, 0x80, 0x00, 0x00},
					},
				},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				tempDir := t.TempDir()
				copyTestFiles(t, tempDir)

				accountMgr, err := NewYAMLAccountManager(tempDir)
				require.NoError(t, err)

				initialCount := len(accountMgr.List())

				err = accountMgr.Create(tt.args.account)
				assert.NoErrorf(t, err, "Create(%v)", tt.args.account)

				// Verify account exists in memory
				retrievedAccount := accountMgr.Get(tt.args.account.Login)
				assert.NotNilf(t, retrievedAccount, "Create(%v)", tt.args.account)
				assert.Equalf(t, &tt.args.account, retrievedAccount, "Create(%v)", tt.args.account)

				// Verify file was created
				filePath := path.Join(tempDir, tt.args.account.Login+".yaml")
				_, err = os.Stat(filePath)
				assert.NoErrorf(t, err, "Create(%v) - file should exist", tt.args.account)

				// Verify list count increased
				assert.Equalf(t, initialCount+1, len(accountMgr.List()), "Create(%v)", tt.args.account)
			})
		}
	})

	t.Run("error cases", func(t *testing.T) {
		type args struct {
			account Account
		}
		tests := []struct {
			name string
			args args
		}{
			{
				name: "returns error when creating account with existing login",
				args: args{
					account: Account{
						Login:    "admin",
						Name:     "Duplicate Admin",
						Password: "password",
						Access:   hotline.AccessBitmap{},
					},
				},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				tempDir := t.TempDir()
				copyTestFiles(t, tempDir)

				accountMgr, err := NewYAMLAccountManager(tempDir)
				require.NoError(t, err)

				err = accountMgr.Create(tt.args.account)
				assert.Errorf(t, err, "Create(%v)", tt.args.account)
			})
		}
	})
}

func TestYAMLAccountManager_Update(t *testing.T) {
	t.Run("successful updates", func(t *testing.T) {
		type args struct {
			account  Account
			newLogin string
		}
		tests := []struct {
			name string
			args args
		}{
			{
				name: "updates account without changing login",
				args: args{
					account: Account{
						Login:    "guest",
						Name:     "Updated Guest",
						Password: "newpassword",
						Access:   hotline.AccessBitmap{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88},
					},
					newLogin: "guest",
				},
			},
			{
				name: "updates account with login change",
				args: args{
					account: Account{
						Login:    "guest",
						Name:     "Renamed Guest",
						Password: "password",
						Access:   hotline.AccessBitmap{0x60, 0x70, 0x0c, 0x20, 0x03, 0x80, 0x00, 0x00},
					},
					newLogin: "renamedguest",
				},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				tempDir := t.TempDir()
				copyTestFiles(t, tempDir)

				accountMgr, err := NewYAMLAccountManager(tempDir)
				require.NoError(t, err)

				err = accountMgr.Update(tt.args.account, tt.args.newLogin)
				assert.NoErrorf(t, err, "Update(%v, %v)", tt.args.account, tt.args.newLogin)

				// Verify updated account exists with new login
				retrievedAccount := accountMgr.Get(tt.args.newLogin)
				assert.NotNilf(t, retrievedAccount, "Update(%v, %v)", tt.args.account, tt.args.newLogin)

				expectedAccount := tt.args.account
				expectedAccount.Login = tt.args.newLogin
				assert.Equalf(t, &expectedAccount, retrievedAccount, "Update(%v, %v)", tt.args.account, tt.args.newLogin)

				// If login changed, verify old login no longer exists
				if tt.args.account.Login != tt.args.newLogin {
					oldAccount := accountMgr.Get(tt.args.account.Login)
					assert.Nilf(t, oldAccount, "Update(%v, %v) - old login should not exist", tt.args.account, tt.args.newLogin)

					// Verify old file was renamed
					oldFilePath := path.Join(tempDir, tt.args.account.Login+".yaml")
					_, err = os.Stat(oldFilePath)
					assert.Truef(t, os.IsNotExist(err), "Update(%v, %v) - old file should not exist", tt.args.account, tt.args.newLogin)
				}

				// Verify new file exists
				newFilePath := path.Join(tempDir, tt.args.newLogin+".yaml")
				_, err = os.Stat(newFilePath)
				assert.NoErrorf(t, err, "Update(%v, %v) - new file should exist", tt.args.account, tt.args.newLogin)
			})
		}
	})
}

func TestYAMLAccountManager_Get(t *testing.T) {
	type args struct {
		login string
	}
	tests := []struct {
		name string
		args args
		want *Account
	}{
		{
			name: "returns existing account",
			args: args{
				login: "admin",
			},
			want: &Account{
				Name:     "admin",
				Login:    "admin",
				Password: "$2a$04$2itGEYx8C1N5bsfRSoC9JuonS3I4YfnyVPZHLSwp7kEInRX0yoB.a",
				Access:   hotline.AccessBitmap{0xff, 0xff, 0xef, 0xff, 0xff, 0x80, 0x00, 0x00},
			},
		},
		{
			name: "returns nil for non-existent account",
			args: args{
				login: "nonexistent",
			},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := t.TempDir()
			copyTestFiles(t, tempDir)

			accountMgr, err := NewYAMLAccountManager(tempDir)
			require.NoError(t, err)

			got := accountMgr.Get(tt.args.login)
			assert.Equalf(t, tt.want, got, "Get(%v)", tt.args.login)
		})
	}
}

func TestYAMLAccountManager_List(t *testing.T) {
	tests := []struct {
		name       string
		wantCount  int
		wantLogins []string
	}{
		{
			name:       "returns all accounts",
			wantCount:  3,
			wantLogins: []string{"admin", "guest", "test-user"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := t.TempDir()
			copyTestFiles(t, tempDir)

			accountMgr, err := NewYAMLAccountManager(tempDir)
			require.NoError(t, err)

			got := accountMgr.List()
			assert.Equalf(t, tt.wantCount, len(got), "List() count")

			// Check that all expected logins are present
			gotLogins := make([]string, len(got))
			for i, account := range got {
				gotLogins[i] = account.Login
			}

			for _, expectedLogin := range tt.wantLogins {
				assert.Containsf(t, gotLogins, expectedLogin, "List() should contain login %s", expectedLogin)
			}
		})
	}
}

// The original servers find an account whatever the case of the login asked for: ADMIN logs in
// to admin, and the account can be opened, changed and deleted under any spelling.
func TestYAMLAccountManager_FindsLoginInAnyCase(t *testing.T) {
	am := emptyAccountManager(t.TempDir())
	require.NoError(t, am.Create(Account{Login: "Guest", Name: "Guest account"}))

	got := am.Get("GUEST")
	require.NotNil(t, got)
	assert.Equal(t, "Guest", got.Login, "the account keeps the login it was made with")
	assert.Nil(t, am.Get("guest2"))

	// An update under another spelling changes the account and does not rename it.
	require.NoError(t, am.Update(Account{Login: "gUEST", Name: "Renamed"}, "gUEST"))
	assert.Equal(t, "Renamed", am.Get("guest").Name)
	assert.Equal(t, []Account{{Login: "Guest", Name: "Renamed"}}, am.List())

	require.NoError(t, am.Delete("guest"))
	assert.Nil(t, am.Get("Guest"))
	assert.ErrorIs(t, am.Delete("guest"), ErrAccountNotFound)
}

func TestYAMLAccountManager_FoldsAccentedLogins(t *testing.T) {
	am := emptyAccountManager(t.TempDir())
	// Mac Roman é and è are distinct even though neither byte is valid UTF-8.
	require.NoError(t, am.Create(Account{Login: "caf\x8e"}))
	require.NoError(t, am.Create(Account{Login: "caf\x8f"}))
	assert.ErrorIs(t, am.Create(Account{Login: "CAFÉ"}), ErrAccountExists)

	reloaded, err := NewYAMLAccountManager(am.accountDir)
	require.NoError(t, err)
	assert.Equal(t, &Account{Login: "caf\x8e"}, reloaded.Get("CAFÉ"))
	assert.Equal(t, &Account{Login: "caf\x8f"}, reloaded.Get("CAFÈ"))
}

// The list was read from a map, so its order changed from one request to the next.
func TestYAMLAccountManager_ListIsOrderedByLogin(t *testing.T) {
	am := emptyAccountManager(t.TempDir())
	for _, login := range []string{"zed", "Bob", "alice", "carol", "Dave", "admin"} {
		require.NoError(t, am.Create(Account{Login: login}))
	}
	for range 5 {
		var logins []string
		for _, a := range am.List() {
			logins = append(logins, a.Login)
		}
		assert.Equal(t, []string{"admin", "alice", "Bob", "carol", "Dave", "zed"}, logins)
	}
}

func TestNewYAMLAccountManager_RejectsMissingLogin(t *testing.T) {
	for _, contents := range []string{"", "Name: Guest\n", "Login: \"\"\n"} {
		dir := t.TempDir()
		name := path.Join(dir, "broken.yaml")
		require.NoError(t, os.WriteFile(name, []byte(contents), 0600))

		_, err := NewYAMLAccountManager(dir)
		require.ErrorIs(t, err, ErrInvalidLogin)
		assert.ErrorContains(t, err, "broken.yaml")
		assert.NoFileExists(t, path.Join(dir, ".yaml"), "migration must not write an unnamed account")
	}
}

// On exFAT and FAT volumes macOS keeps a "._" file beside each account file. The loader passes
// over it, and still loads an account whose login begins with "._".
func TestNewYAMLAccountManager_SkipsAppleDoubleFiles(t *testing.T) {
	dir := t.TempDir()
	am := emptyAccountManager(dir)
	require.NoError(t, am.Create(Account{Login: "bob", Name: "Bob"}))
	require.NoError(t, am.Create(Account{Login: "._dotted", Name: "Dotted"}))
	require.FileExists(t, path.Join(dir, "._dotted.yaml"))
	sideFile := append([]byte{0x00, 0x05, 0x16, 0x07, 0x00, 0x02, 0x00, 0x00}, "Mac OS X        "...)
	require.NoError(t, os.WriteFile(path.Join(dir, "._bob.yaml"), sideFile, 0600))

	loaded, err := NewYAMLAccountManager(dir)
	require.NoError(t, err)
	var logins []string
	for _, account := range loaded.List() {
		logins = append(logins, account.Login)
	}
	assert.Equal(t, []string{"._dotted", "bob"}, logins)

	// Only a "._" file is passed over: the same contents under another name are a broken account.
	require.NoError(t, os.WriteFile(path.Join(dir, "carol.yaml"), sideFile, 0600))
	_, err = NewYAMLAccountManager(dir)
	assert.ErrorContains(t, err, "carol.yaml")
}

func TestYAMLAccountManager_ReplacesAccountFile(t *testing.T) {
	for _, login := range []string{"guest", "renamed", "Guest"} {
		t.Run(login, func(t *testing.T) {
			dir := t.TempDir()
			am := emptyAccountManager(dir)
			account := Account{Login: "guest", Name: "Original"}
			require.NoError(t, am.Create(account))
			name := path.Join(dir, "guest.yaml")
			require.NoError(t, os.Chmod(name, 0600))
			before, err := os.ReadFile(name)
			require.NoError(t, err)

			// A reader that opened the file before the update must still see the original YAML.
			reader, err := os.Open(name)
			require.NoError(t, err)
			defer func() { require.NoError(t, reader.Close()) }()
			original, err := reader.Stat()
			require.NoError(t, err)

			account.Name = "Updated"
			require.NoError(t, am.Update(account, login))
			got, err := io.ReadAll(reader)
			require.NoError(t, err)
			assert.Equal(t, string(before), string(got))

			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			assert.Equal(t, login+".yaml", entries[0].Name())
			info, err := entries[0].Info()
			require.NoError(t, err)
			assert.Equal(t, original.Mode().Perm(), info.Mode().Perm())

			reloaded, err := NewYAMLAccountManager(dir)
			require.NoError(t, err)
			account.Login = login
			assert.Equal(t, &account, reloaded.Get(login))
		})
	}
}

func TestYAMLAccountManager_ProtectsUncachedFile(t *testing.T) {
	dir := t.TempDir()
	am := emptyAccountManager(dir)
	guest := Account{Login: "guest"}
	require.NoError(t, am.Create(guest))
	name := path.Join(dir, "other.yaml")
	require.NoError(t, os.WriteFile(name, []byte("Login: other\n"), 0600))

	assert.ErrorIs(t, am.Create(Account{Login: "other"}), ErrAccountExists)
	assert.ErrorIs(t, am.Update(guest, "other"), ErrAccountExists)
	assert.Equal(t, []Account{guest}, am.List())
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	assert.Equal(t, "Login: other\n", string(data))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 2)
}

// A new account file is put in place without a hard link, which exFAT and FAT volumes lack. The
// name is taken first, and given up again if the finished file cannot be moved to it.
func TestPublishAccountFile_NewAccount(t *testing.T) {
	dir := t.TempDir()
	staged, name := path.Join(dir, ".account-staged.tmp"), path.Join(dir, "bob.yaml")
	require.NoError(t, os.WriteFile(staged, []byte("Login: bob\n"), 0640))

	stagedInfo, err := os.Stat(staged)
	require.NoError(t, err)

	require.NoError(t, publishAccountFile(staged, "", name))
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	assert.Equal(t, "Login: bob\n", string(data))
	info, err := os.Stat(name)
	require.NoError(t, err)
	assert.Equal(t, stagedInfo.Mode().Perm(), info.Mode().Perm(), "the file keeps the mode it was staged with")
	assert.NoFileExists(t, staged)

	// The staged file is gone, so a second account cannot be moved into place.
	other := path.Join(dir, "carol.yaml")
	require.Error(t, publishAccountFile(staged, "", other))
	assert.NoFileExists(t, other, "the name taken for the account is given up")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestYAMLAccountManager_RollsBackFailedRename(t *testing.T) {
	dir := t.TempDir()
	guest := Account{Login: "guest"}
	am := emptyAccountManager(dir)
	am.accounts[loginKey(guest.Login)] = storedAccount{guest, path.Join(dir, "guest.yaml")}

	// A directory can be renamed, but the staged file cannot replace it.
	require.NoError(t, os.Mkdir(path.Join(dir, "guest.yaml"), 0700))
	require.Error(t, am.Update(guest, "renamed"))
	assert.Equal(t, []Account{guest}, am.List())
	assert.DirExists(t, path.Join(dir, "guest.yaml"))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}
