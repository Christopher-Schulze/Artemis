package profile

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// The master key of the credential store lives in the secret store of the
// operating system: the login keychain on macOS and the Secret Service on Linux.
// A key file is a development aid that the operator has to choose explicitly.
const (
	masterKeySize       = 32
	platformKeyService  = "artemis-browser-credentials"
	platformKeyAccount  = "master-key"
	platformKeyTimeout  = 15 * time.Second
	keychainNotFound    = 44 // errSecItemNotFound as the exit code of security(1)
	KeySourceKeychain   = "macos_keychain"
	KeySourceSecretTool = "linux_secret_service"
	KeySourceFile       = "file"
)

// legacyKeyNames are key files of earlier layouts next to the credential store.
var legacyKeyNames = []string{".encryption-key", ".master-key"}

// ErrKeyNotFound means that a source works and holds no key yet. Every other
// error leaves the state of the key unknown, so no new key may be created.
var ErrKeyNotFound = errors.New("credential key: not found")

// KeySource holds one master key.
type KeySource interface {
	Name() string
	Load(ctx context.Context) ([]byte, error)
	Store(ctx context.Context, key []byte) error
}

// BrowserProfileKeyHealth says whether credentials may be used and where their key
// comes from.
type BrowserProfileKeyHealth struct {
	Approved bool   `json:"approved"`
	Degraded bool   `json:"degraded"`
	Source   string `json:"source"`
	Reason   string `json:"reason,omitempty"`
}

// commandRunner runs one platform tool. The secret goes through stdin, because
// arguments are visible to other processes.
type commandRunner func(ctx context.Context, stdin, name string, args ...string) (stdout string, exitCode int, err error)

func runPlatformTool(ctx context.Context, stdin, name string, args ...string) (string, int, error) {
	ctx, cancel := context.WithTimeout(ctx, platformKeyTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, name, args...) // #nosec G204 -- fixed platform tools with constant arguments; no shell.
	command.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && ctx.Err() == nil {
		return stdout.String(), exit.ExitCode(), fmt.Errorf("%s: exit %d: %s", name, exit.ExitCode(), strings.TrimSpace(stderr.String()))
	}
	if ctx.Err() != nil {
		return "", -1, fmt.Errorf("%s: %w", name, ctx.Err())
	}
	return stdout.String(), 0, err
}

type platformKeySource struct {
	name string
	run  commandRunner
}

// PlatformKeySource returns the secret store of this operating system.
func PlatformKeySource() (KeySource, error) {
	switch runtime.GOOS {
	case "darwin":
		return platformKeySource{KeySourceKeychain, runPlatformTool}, nil
	case "linux":
		return platformKeySource{KeySourceSecretTool, runPlatformTool}, nil
	}
	return nil, fmt.Errorf("credential key: no secret store is supported on %s", runtime.GOOS)
}

func (s platformKeySource) Name() string { return s.name }

func (s platformKeySource) Load(ctx context.Context) ([]byte, error) {
	var output string
	var code int
	var err error
	if s.name == KeySourceKeychain {
		output, code, err = s.run(ctx, "", "security", "find-generic-password", "-s", platformKeyService, "-a", platformKeyAccount, "-w")
		if err != nil && code == keychainNotFound {
			return nil, ErrKeyNotFound
		}
	} else {
		output, code, err = s.run(ctx, "", "secret-tool", "lookup", "service", platformKeyService, "account", platformKeyAccount)
		// secret-tool prints nothing and exits with 1 for a missing entry; a locked or
		// absent service explains itself.
		if err != nil && code == 1 && strings.HasSuffix(err.Error(), "exit 1: ") {
			return nil, ErrKeyNotFound
		}
	}
	if err != nil {
		return nil, fmt.Errorf("credential key: %s: %w", s.name, err)
	}
	return decodeMasterKey(output)
}

func (s platformKeySource) Store(ctx context.Context, key []byte) error {
	encoded := hex.EncodeToString(key)
	var err error
	if s.name == KeySourceKeychain {
		// Without -U an existing entry of another process is never replaced.
		_, _, err = s.run(ctx, fmt.Sprintf("add-generic-password -s %s -a %s -w %s\n", platformKeyService, platformKeyAccount, encoded), "security", "-i")
	} else {
		_, _, err = s.run(ctx, encoded, "secret-tool", "store", "--label=Artemis browser credentials", "service", platformKeyService, "account", platformKeyAccount)
	}
	if err != nil {
		return fmt.Errorf("credential key: %s: store: %w", s.name, err)
	}
	return nil
}

// FileKeySource keeps the key in a private file. It is for development and for
// hosts without a secret store, and reports degraded health.
func FileKeySource(path string) KeySource { return fileKeySource{path} }

type fileKeySource struct{ path string }

func (s fileKeySource) Name() string { return KeySourceFile }

func (s fileKeySource) Load(context.Context) ([]byte, error) {
	file, err := os.OpenFile(s.path, os.O_RDONLY|syscall.O_NOFOLLOW, 0) // #nosec G304 -- the operator names the key file.
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrKeyNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("credential key: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("credential key: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 256 {
		return nil, fmt.Errorf("credential key: %s must be a regular file that only its owner can read", s.path)
	}
	raw := make([]byte, info.Size())
	if _, err := file.ReadAt(raw, 0); err != nil && info.Size() > 0 {
		return nil, fmt.Errorf("credential key: %w", err)
	}
	return decodeMasterKey(string(raw))
}

func (s fileKeySource) Store(_ context.Context, key []byte) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("credential key: %w", err)
	}
	file, err := os.OpenFile(s.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- the operator names the key file.
	if err != nil {
		return fmt.Errorf("credential key: %w", err)
	}
	_, writeErr := file.WriteString(hex.EncodeToString(key) + "\n")
	return errors.Join(writeErr, file.Sync(), file.Close())
}

func decodeMasterKey(encoded string) ([]byte, error) {
	key, err := hex.DecodeString(strings.TrimSpace(encoded))
	if err != nil || len(key) != masterKeySize {
		return nil, errors.New("credential key: the stored value is not a 256-bit key")
	}
	return key, nil
}

// OpenCredentialStore opens the encrypted store at path with the key of source. A
// key file of an earlier layout moves into source first. A new key is created only
// while no credential exists that another key has sealed. Without an approved key
// there is no store: the health says why.
func OpenCredentialStore(ctx context.Context, path string, source KeySource) (*CredentialStore, BrowserProfileKeyHealth, error) {
	if source == nil {
		return nil, BrowserProfileKeyHealth{Reason: "no key source"}, errors.New("credential key: a key source is required")
	}
	health := BrowserProfileKeyHealth{Source: source.Name(), Degraded: source.Name() == KeySourceFile}
	var store *CredentialStore
	// Two processes that start at once must agree on one new key.
	err := withFileLock(path+".key.lock", func() (err error) {
		store, err = openWithKey(ctx, path, source)
		return err
	})
	if err != nil {
		health.Reason = err.Error()
		return nil, health, err
	}
	health.Approved = true
	if health.Degraded {
		health.Reason = "the key lies in a file beside the data it protects"
	}
	return store, health, nil
}

func openWithKey(ctx context.Context, path string, source KeySource) (*CredentialStore, error) {
	key, err := source.Load(ctx)
	if err != nil && !errors.Is(err, ErrKeyNotFound) {
		return nil, err
	}
	key, err = migrateLegacyKeys(ctx, path, source, key)
	if err != nil {
		return nil, err
	}
	if key == nil {
		if info, statErr := os.Stat(path); statErr == nil && info.Size() > 0 {
			return nil, fmt.Errorf("credential key: %s holds credentials but %s has no key for them", path, source.Name())
		} else if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
			return nil, fmt.Errorf("credential key: %w", statErr)
		}
		key = make([]byte, masterKeySize)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("credential key: %w", err)
		}
		if key, err = storeVerified(ctx, source, key); err != nil {
			return nil, err
		}
	}
	store, err := NewCredentialStore(path, key)
	if err != nil {
		return nil, err
	}
	if err := store.reseal(key); err != nil {
		return nil, fmt.Errorf("credential key: the key in %s does not open %s: %w", source.Name(), path, err)
	}
	return store, nil
}

// storeVerified stores a key and returns what the source holds then. A key that
// another process stored first wins.
func storeVerified(ctx context.Context, source KeySource, key []byte) ([]byte, error) {
	storeErr := source.Store(ctx, key)
	held, err := source.Load(ctx)
	if err != nil {
		return nil, errors.Join(storeErr, err)
	}
	return held, nil
}

// migrateLegacyKeys moves key files of earlier layouts into source. A file counts
// only when its key opens the stored credentials. If source already holds another
// key, the credentials are sealed again under that one. The file is erased last, and
// stays when anything is in doubt.
func migrateLegacyKeys(ctx context.Context, storePath string, source KeySource, key []byte) ([]byte, error) {
	for _, name := range legacyKeyNames {
		path := filepath.Join(filepath.Dir(storePath), name)
		if file, ok := source.(fileKeySource); ok && filepath.Clean(file.path) == path {
			continue
		}
		legacy, err := fileKeySource{path}.Load(ctx)
		if errors.Is(err, ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		store, err := NewCredentialStore(storePath, legacy)
		if err != nil {
			return nil, err
		}
		count, err := store.contents()
		if err != nil {
			continue
		}
		if key == nil {
			if key, err = storeVerified(ctx, source, legacy); err != nil {
				return nil, err
			}
		}
		if subtle.ConstantTimeCompare(key, legacy) != 1 {
			if count == 0 {
				continue
			}
			if err := store.reseal(key); err != nil {
				return nil, err
			}
		}
		if err := eraseKeyFile(path); err != nil {
			return nil, err
		}
	}
	return key, nil
}

func eraseKeyFile(path string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NOFOLLOW, 0) // #nosec G304 -- fixed legacy name beside the credential store.
	if err != nil {
		return fmt.Errorf("credential key: erase %s: %w", path, err)
	}
	info, err := file.Stat()
	if err == nil {
		_, err = file.WriteAt(make([]byte, info.Size()), 0)
	}
	if err := errors.Join(err, file.Sync(), file.Close(), os.Remove(path)); err != nil {
		return fmt.Errorf("credential key: erase %s: %w", path, err)
	}
	return nil
}
