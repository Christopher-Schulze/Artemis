package profile

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const runtimeSchemaVersion = 1

var opaqueProfileIDPattern = regexp.MustCompile(`^pro_[0-9a-f]{32}$`)

type SessionID string
type ProfileID string
type ContextID string
type PageID string

type ProfileClass string

const (
	ProfileEphemeral  ProfileClass = "ephemeral"
	ProfilePersistent ProfileClass = "persistent"
	ProfileAttached   ProfileClass = "attached"
)

type RuntimeSessionState string

const (
	SessionOpening RuntimeSessionState = "opening"
	SessionActive  RuntimeSessionState = "active"
	SessionClosing RuntimeSessionState = "closing"
	SessionClosed  RuntimeSessionState = "closed"
	SessionExpired RuntimeSessionState = "expired"
	SessionCrashed RuntimeSessionState = "crashed"
)

type ResourceLimits struct {
	MaxPages         int           `json:"max_pages"`
	MaxMemoryBytes   int64         `json:"max_memory_bytes"`
	MaxDiskBytes     int64         `json:"max_disk_bytes"`
	MaxDownloadBytes int64         `json:"max_download_bytes"`
	MaxLifetime      time.Duration `json:"max_lifetime"`
}

func DefaultResourceLimits() ResourceLimits {
	return ResourceLimits{MaxPages: 16, MaxMemoryBytes: 2 << 30, MaxDiskBytes: 5 << 30, MaxDownloadBytes: 1 << 30, MaxLifetime: 24 * time.Hour}
}

type ResourceUsage struct {
	Pages         int   `json:"pages"`
	MemoryBytes   int64 `json:"memory_bytes"`
	DiskBytes     int64 `json:"disk_bytes"`
	DownloadBytes int64 `json:"download_bytes"`
}

type DownloadRecord struct {
	ID        string    `json:"id"`
	Filename  string    `json:"filename"`
	MIME      string    `json:"mime"`
	Size      int64     `json:"size"`
	SHA256    string    `json:"sha256"`
	CreatedAt time.Time `json:"created_at"`
}

type RuntimeSession struct {
	directory    profileDirectory
	ID           SessionID           `json:"id"`
	ProfileID    ProfileID           `json:"profile_id"`
	ContextID    ContextID           `json:"context_id"`
	OwnerUserRef string              `json:"owner_user_ref"`
	Class        ProfileClass        `json:"class"`
	State        RuntimeSessionState `json:"state"`
	DataDir      string              `json:"data_dir"`
	CreatedAt    time.Time           `json:"created_at"`
	ExpiresAt    time.Time           `json:"expires_at"`
	ClosedAt     time.Time           `json:"closed_at,omitempty"`
	Usage        ResourceUsage       `json:"usage"`
	Limits       ResourceLimits      `json:"limits"`
	Pages        map[PageID]string   `json:"pages"`
	Recovered    bool                `json:"recovered"`
	CrashMarker  bool                `json:"crash_marker"`
	Permissions  map[string][]string `json:"permissions"`
	Downloads    []DownloadRecord    `json:"downloads"`
}

type runtimeManifest struct {
	Version  int                           `json:"version"`
	Sessions map[SessionID]*RuntimeSession `json:"sessions"`
}

type RuntimeManager struct {
	mu       sync.RWMutex
	root     string
	manifest string
	sessions map[SessionID]*RuntimeSession
	locks    map[ProfileID]*os.File
	now      func() time.Time
}

type OpenSessionRequest struct {
	ProfileID    ProfileID      `json:"profile_id"`
	OwnerUserRef string         `json:"owner_user_ref"`
	Class        ProfileClass   `json:"class"`
	DataDir      string         `json:"data_dir,omitempty"`
	Limits       ResourceLimits `json:"limits"`
	Lifetime     time.Duration  `json:"lifetime"`
}

type ProfileArchive struct {
	Version      int          `json:"version"`
	ProfileID    ProfileID    `json:"profile_id"`
	OwnerUserRef string       `json:"owner_user_ref"`
	ExportedAt   time.Time    `json:"exported_at"`
	StorageState StorageState `json:"storage_state"`
}

type RuntimeFailure string

const (
	FailureInvalid  RuntimeFailure = "invalid"
	FailureDenied   RuntimeFailure = "denied"
	FailureNotFound RuntimeFailure = "not_found"
	FailureConflict RuntimeFailure = "conflict"
	FailureLimit    RuntimeFailure = "resource_limit"
	FailureCorrupt  RuntimeFailure = "corrupt_state"
)

type RuntimeError struct {
	Class RuntimeFailure
	Op    string
	Msg   string
}

func (e *RuntimeError) Error() string { return "profile runtime " + e.Op + ": " + e.Msg }

func NewRuntimeManager(root string) (*RuntimeManager, error) {
	if strings.TrimSpace(root) == "" {
		return nil, &RuntimeError{Class: FailureInvalid, Op: "new", Msg: "root required"}
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("profile runtime: create root: %w", err)
	}
	m := &RuntimeManager{root: root, manifest: filepath.Join(root, "sessions.json"), sessions: make(map[SessionID]*RuntimeSession), locks: make(map[ProfileID]*os.File), now: time.Now}
	if err := m.load(); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *RuntimeManager) Open(ctx context.Context, request OpenSessionRequest) (*RuntimeSession, error) {
	if ctx == nil {
		return nil, &RuntimeError{Class: FailureInvalid, Op: "open", Msg: "context required"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if (!profileNamePattern.MatchString(string(request.ProfileID)) && !opaqueProfileIDPattern.MatchString(string(request.ProfileID))) || !ownerRefPattern.MatchString(request.OwnerUserRef) {
		return nil, &RuntimeError{Class: FailureInvalid, Op: "open", Msg: "profile and owner required"}
	}
	if request.Class != ProfileEphemeral && request.Class != ProfilePersistent && request.Class != ProfileAttached {
		return nil, &RuntimeError{Class: FailureInvalid, Op: "open", Msg: "invalid profile class"}
	}
	limits := normalizeLimits(request.Limits)
	lifetime := request.Lifetime
	if lifetime <= 0 || lifetime > limits.MaxLifetime {
		lifetime = limits.MaxLifetime
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if request.Class == ProfilePersistent {
		if err := m.lockProfile(request.ProfileID); err != nil {
			return nil, err
		}
	}
	fail := func(err error) (*RuntimeSession, error) {
		if request.Class == ProfilePersistent {
			err = errors.Join(err, m.unlockProfile(request.ProfileID))
		}
		return nil, err
	}
	id, err := newOpaqueID("ses")
	if err != nil {
		return fail(err)
	}
	contextID, err := newOpaqueID("ctx")
	if err != nil {
		return fail(err)
	}
	dataDir := request.DataDir
	if request.Class == ProfileEphemeral {
		if dataDir != "" {
			return fail(&RuntimeError{Class: FailureDenied, Op: "open", Msg: "ephemeral directory is runtime-owned"})
		}
		dataDir = filepath.Join(m.root, "ephemeral", id)
	} else if dataDir == "" {
		dataDir = filepath.Join(m.root, string(request.Class), string(request.ProfileID))
	}
	if err := ensureContained(m.root, dataDir); err != nil {
		return fail(err)
	}
	directory, err := prepareProfileDirectory(m.root, dataDir)
	if err != nil {
		return fail(fmt.Errorf("profile runtime open: data dir: %w", err))
	}
	if request.Class == ProfileEphemeral && !directory.created {
		return fail(&RuntimeError{Class: FailureConflict, Op: "open", Msg: "ephemeral directory already exists"})
	}
	created := m.now().UTC()
	s := &RuntimeSession{ID: SessionID(id), ProfileID: request.ProfileID, ContextID: ContextID(contextID), OwnerUserRef: request.OwnerUserRef, Class: request.Class, State: SessionActive, DataDir: dataDir, CreatedAt: created, ExpiresAt: created.Add(lifetime), Limits: limits, Pages: make(map[PageID]string), Permissions: make(map[string][]string), CrashMarker: true}
	s.directory = directory
	m.sessions[s.ID] = s
	if err := m.persistLocked(); err != nil {
		delete(m.sessions, s.ID)
		return fail(errors.Join(err, directory.removeOwned(false)))
	}
	return cloneSession(s), nil
}

func (m *RuntimeManager) Get(id SessionID, owner string) (*RuntimeSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[id]
	if !ok {
		return nil, &RuntimeError{Class: FailureNotFound, Op: "get", Msg: "session not found"}
	}
	if s.OwnerUserRef != owner {
		return nil, &RuntimeError{Class: FailureDenied, Op: "get", Msg: "owner mismatch"}
	}
	return cloneSession(s), nil
}

func (m *RuntimeManager) List(owner string) []*RuntimeSession {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make([]*RuntimeSession, 0)
	for _, session := range m.sessions {
		if session.OwnerUserRef == owner {
			result = append(result, cloneSession(session))
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}

func (m *RuntimeManager) ExportProfile(id ProfileID, owner string, cookies *CookieStore, storage *StorageManager) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	found := false
	for _, session := range m.sessions {
		if session.ProfileID != id {
			continue
		}
		if session.OwnerUserRef != owner {
			return nil, &RuntimeError{Class: FailureDenied, Op: "export", Msg: "owner mismatch"}
		}
		found = true
	}
	if !found {
		return nil, &RuntimeError{Class: FailureNotFound, Op: "export", Msg: "profile not found"}
	}
	state, err := ExportStorageState(cookies, storage, nil)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(ProfileArchive{Version: runtimeSchemaVersion, ProfileID: id, OwnerUserRef: owner, ExportedAt: m.now().UTC(), StorageState: *state}, "", "  ")
}

func (m *RuntimeManager) ImportProfile(data []byte, owner string, cookies *CookieStore, storage *StorageManager) (ProfileID, error) {
	var archive ProfileArchive
	if err := json.Unmarshal(data, &archive); err != nil {
		return "", &RuntimeError{Class: FailureCorrupt, Op: "import", Msg: err.Error()}
	}
	if archive.Version != runtimeSchemaVersion || archive.ProfileID == "" || archive.OwnerUserRef != owner {
		return "", &RuntimeError{Class: FailureDenied, Op: "import", Msg: "archive identity or version rejected"}
	}
	if _, err := ImportStorageState(&archive.StorageState, cookies, storage); err != nil {
		return "", err
	}
	return archive.ProfileID, nil
}

func (m *RuntimeManager) ResetProfile(ctx context.Context, id ProfileID, owner string) error {
	if ctx == nil {
		return &RuntimeError{Class: FailureInvalid, Op: "reset", Msg: "context required"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	dataDir := ""
	for _, session := range m.sessions {
		if session.ProfileID != id {
			continue
		}
		if session.OwnerUserRef != owner {
			return &RuntimeError{Class: FailureDenied, Op: "reset", Msg: "owner mismatch"}
		}
		if session.State == SessionActive {
			return &RuntimeError{Class: FailureConflict, Op: "reset", Msg: "profile has active session"}
		}
		dataDir = session.DataDir
	}
	if dataDir == "" {
		return &RuntimeError{Class: FailureNotFound, Op: "reset", Msg: "profile not found"}
	}
	if err := ensureContained(m.root, dataDir); err != nil {
		return err
	}
	if err := os.RemoveAll(dataDir); err != nil {
		return err
	}
	return os.MkdirAll(dataDir, 0o700)
}

func (m *RuntimeManager) RegisterPage(id SessionID, owner, targetID string) (PageID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.authorizeLocked(id, owner, "register page")
	if err != nil {
		return "", err
	}
	if s.State != SessionActive {
		return "", &RuntimeError{Class: FailureConflict, Op: "register page", Msg: "session is not active"}
	}
	if s.Usage.Pages >= s.Limits.MaxPages {
		return "", &RuntimeError{Class: FailureLimit, Op: "register page", Msg: "page limit reached"}
	}
	value, err := newOpaqueID("pag")
	if err != nil {
		return "", err
	}
	pageID := PageID(value)
	s.Pages[pageID] = targetID
	s.Usage.Pages = len(s.Pages)
	if err := m.persistLocked(); err != nil {
		delete(s.Pages, pageID)
		s.Usage.Pages = len(s.Pages)
		return "", err
	}
	return pageID, nil
}

func (m *RuntimeManager) ClosePage(id SessionID, pageID PageID, owner string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.authorizeLocked(id, owner, "close page")
	if err != nil {
		return err
	}
	if _, ok := s.Pages[pageID]; !ok {
		return &RuntimeError{Class: FailureNotFound, Op: "close page", Msg: "page not found in session"}
	}
	delete(s.Pages, pageID)
	s.Usage.Pages = len(s.Pages)
	return m.persistLocked()
}

func (m *RuntimeManager) SwitchProfile(ctx context.Context, current SessionID, owner string, next OpenSessionRequest) (*RuntimeSession, error) {
	currentSession, err := m.Get(current, owner)
	if err != nil {
		return nil, err
	}
	if currentSession.State != SessionActive {
		return nil, &RuntimeError{Class: FailureConflict, Op: "switch", Msg: "current session is not active"}
	}
	next.OwnerUserRef = owner
	if err := m.Close(ctx, current, owner); err != nil {
		return nil, err
	}
	return m.Open(ctx, next)
}

func (m *RuntimeManager) ResolvePage(sessionID SessionID, pageID PageID, owner string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, err := m.authorizeLocked(sessionID, owner, "resolve page")
	if err != nil {
		return "", err
	}
	target, ok := s.Pages[pageID]
	if !ok {
		return "", &RuntimeError{Class: FailureNotFound, Op: "resolve page", Msg: "page not found in session"}
	}
	return target, nil
}

func (m *RuntimeManager) Account(id SessionID, owner string, usage ResourceUsage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.authorizeLocked(id, owner, "account")
	if err != nil {
		return err
	}
	usage.Pages = len(s.Pages)
	if usage.Pages > s.Limits.MaxPages || usage.MemoryBytes > s.Limits.MaxMemoryBytes || usage.DiskBytes > s.Limits.MaxDiskBytes || usage.DownloadBytes > s.Limits.MaxDownloadBytes {
		return &RuntimeError{Class: FailureLimit, Op: "account", Msg: "resource limit exceeded"}
	}
	previous := s.Usage
	s.Usage = usage
	if err := m.persistLocked(); err != nil {
		s.Usage = previous
		return err
	}
	return nil
}

func (m *RuntimeManager) RecordPermission(id SessionID, owner, origin string, permissions []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.authorizeLocked(id, owner, "record permission")
	if err != nil {
		return err
	}
	if strings.TrimSpace(origin) == "" {
		return &RuntimeError{Class: FailureInvalid, Op: "record permission", Msg: "origin required"}
	}
	values := append([]string(nil), permissions...)
	sort.Strings(values)
	previous, existed := s.Permissions[origin]
	s.Permissions[origin] = values
	if err := m.persistLocked(); err != nil {
		if existed {
			s.Permissions[origin] = previous
		} else {
			delete(s.Permissions, origin)
		}
		return err
	}
	return nil
}

func (m *RuntimeManager) RecordDownload(id SessionID, owner string, record DownloadRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.authorizeLocked(id, owner, "record download")
	if err != nil {
		return err
	}
	if record.Size < 0 || record.Size+s.Usage.DownloadBytes > s.Limits.MaxDownloadBytes {
		return &RuntimeError{Class: FailureLimit, Op: "record download", Msg: "download limit exceeded"}
	}
	if record.ID == "" {
		value, err := newOpaqueID("dl")
		if err != nil {
			return err
		}
		record.ID = value
	}
	if record.CreatedAt.IsZero() {
		record.CreatedAt = m.now().UTC()
	}
	s.Downloads = append(s.Downloads, record)
	s.Usage.DownloadBytes += record.Size
	if err := m.persistLocked(); err != nil {
		s.Downloads = s.Downloads[:len(s.Downloads)-1]
		s.Usage.DownloadBytes -= record.Size
		return err
	}
	return nil
}

func (m *RuntimeManager) Close(ctx context.Context, id SessionID, owner string) error {
	if ctx == nil {
		return &RuntimeError{Class: FailureInvalid, Op: "close", Msg: "context required"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.authorizeLocked(id, owner, "close")
	if err != nil {
		return err
	}
	if s.State != SessionActive {
		return &RuntimeError{Class: FailureConflict, Op: "close", Msg: "session is not active"}
	}
	s.State = SessionClosing
	s.Pages = make(map[PageID]string)
	s.Usage.Pages = 0
	s.State = SessionClosed
	s.ClosedAt = m.now().UTC()
	s.CrashMarker = false
	var cleanupErr error
	if s.Class == ProfilePersistent {
		cleanupErr = m.unlockProfile(s.ProfileID)
	} else if s.Class == ProfileEphemeral {
		cleanupErr = s.directory.removeOwned(true)
	}
	return errors.Join(cleanupErr, m.persistLocked())
}

func (m *RuntimeManager) Expire(ctx context.Context) ([]SessionID, error) {
	if ctx == nil {
		return nil, &RuntimeError{Class: FailureInvalid, Op: "expire", Msg: "context required"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now().UTC()
	var expired []SessionID
	var unlockErr error
	for _, s := range m.sessions {
		if s.State != SessionActive || now.Before(s.ExpiresAt) {
			continue
		}
		if s.Class == ProfileEphemeral {
			unlockErr = errors.Join(unlockErr, s.directory.removeOwned(true))
		}
		s.State = SessionExpired
		s.ClosedAt = now
		s.CrashMarker = false
		s.Pages = make(map[PageID]string)
		s.Usage.Pages = 0
		if s.Class == ProfilePersistent {
			unlockErr = errors.Join(unlockErr, m.unlockProfile(s.ProfileID))
		}
		expired = append(expired, s.ID)
	}
	sort.Slice(expired, func(i, j int) bool { return expired[i] < expired[j] })
	return expired, errors.Join(unlockErr, m.persistLocked())
}

func (m *RuntimeManager) DeleteProfile(ctx context.Context, profileID ProfileID, owner string) error {
	if ctx == nil {
		return &RuntimeError{Class: FailureInvalid, Op: "delete profile", Msg: "context required"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	found := false
	for _, s := range m.sessions {
		if s.ProfileID == profileID {
			found = true
		}
		if s.ProfileID == profileID && s.OwnerUserRef != owner {
			return &RuntimeError{Class: FailureDenied, Op: "delete profile", Msg: "owner mismatch"}
		}
		if s.ProfileID == profileID && s.State == SessionActive {
			return &RuntimeError{Class: FailureConflict, Op: "delete profile", Msg: "profile has active session"}
		}
	}
	if !found {
		return &RuntimeError{Class: FailureNotFound, Op: "delete profile", Msg: "profile not found"}
	}
	path := filepath.Join(m.root, "persistent", string(profileID))
	if err := ensureContained(m.root, path); err != nil {
		return err
	}
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	for id, s := range m.sessions {
		if s.ProfileID == profileID {
			delete(m.sessions, id)
		}
	}
	return m.persistLocked()
}

func (m *RuntimeManager) load() error {
	data, err := os.ReadFile(m.manifest)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("profile runtime load: %w", err)
	}
	var manifest runtimeManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return &RuntimeError{Class: FailureCorrupt, Op: "load", Msg: err.Error()}
	}
	migrated := false
	if manifest.Version == 0 {
		manifest.Version = runtimeSchemaVersion
		migrated = true
	}
	if manifest.Version != runtimeSchemaVersion {
		return &RuntimeError{Class: FailureCorrupt, Op: "load", Msg: fmt.Sprintf("unsupported schema %d", manifest.Version)}
	}
	recoveredAny := migrated
	for id, session := range manifest.Sessions {
		if session == nil || session.ID != id || session.ProfileID == "" || session.OwnerUserRef == "" {
			return &RuntimeError{Class: FailureCorrupt, Op: "load", Msg: "invalid session record"}
		}
		if session.Pages == nil {
			session.Pages = make(map[PageID]string)
		}
		if session.Permissions == nil {
			session.Permissions = make(map[string][]string)
		}
		if session.CrashMarker && session.State == SessionActive {
			session.State = SessionCrashed
			session.Recovered = true
			session.Pages = make(map[PageID]string)
			session.Usage.Pages = 0
			recoveredAny = true
		}
		m.sessions[id] = session
	}
	if recoveredAny {
		return m.persistLocked()
	}
	return nil
}

func (m *RuntimeManager) persistLocked() (returnErr error) {
	data, err := json.MarshalIndent(runtimeManifest{Version: runtimeSchemaVersion, Sessions: m.sessions}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(m.root, ".sessions-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if cleanupErr := removeTemporaryFile(tmpName); cleanupErr != nil {
			returnErr = errors.Join(returnErr, cleanupErr)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return closeTemporaryFile(tmp, err)
	}
	if _, err := tmp.Write(data); err != nil {
		return closeTemporaryFile(tmp, err)
	}
	if err := tmp.Sync(); err != nil {
		return closeTemporaryFile(tmp, err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, m.manifest)
}

func (m *RuntimeManager) authorizeLocked(id SessionID, owner, op string) (*RuntimeSession, error) {
	s, ok := m.sessions[id]
	if !ok {
		return nil, &RuntimeError{Class: FailureNotFound, Op: op, Msg: "session not found"}
	}
	if owner == "" || s.OwnerUserRef != owner {
		return nil, &RuntimeError{Class: FailureDenied, Op: op, Msg: "owner mismatch"}
	}
	return s, nil
}

func (m *RuntimeManager) lockProfile(id ProfileID) error {
	if _, exists := m.locks[id]; exists {
		return &RuntimeError{Class: FailureConflict, Op: "lock", Msg: "profile already open"}
	}
	lockDir := filepath.Join(m.root, "locks")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return err
	}
	lockPath := filepath.Clean(filepath.Join(lockDir, string(id)+".lock"))
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		if !staleProcessLock(lockPath) {
			return &RuntimeError{Class: FailureConflict, Op: "lock", Msg: "profile locked by another process"}
		}
		if removeErr := os.Remove(lockPath); removeErr != nil {
			return removeErr
		}
		file, err = os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	}
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(file, "%d\n", os.Getpid()); err != nil {
		return errors.Join(err, file.Close(), os.Remove(lockPath))
	}
	if err := file.Sync(); err != nil {
		return errors.Join(err, file.Close(), os.Remove(lockPath))
	}
	m.locks[id] = file
	return nil
}

func staleProcessLock(path string) bool {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return false
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return true
	}
	err = process.Signal(syscall.Signal(0))
	return errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH)
}

func (m *RuntimeManager) unlockProfile(id ProfileID) error {
	file, ok := m.locks[id]
	if !ok {
		return nil
	}
	name := file.Name()
	delete(m.locks, id)
	owned, err := file.Stat()
	if err != nil {
		return errors.Join(err, file.Close())
	}
	current, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return file.Close()
	}
	if err != nil || !os.SameFile(owned, current) {
		return errors.Join(errors.New("profile lock changed, refusing removal"), err, file.Close())
	}
	var cleanupErr error
	if err := file.Close(); err != nil {
		cleanupErr = errors.Join(cleanupErr, fmt.Errorf("close profile lock: %w", err))
	}
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove profile lock: %w", err))
	}
	return cleanupErr
}

func normalizeLimits(limits ResourceLimits) ResourceLimits {
	defaults := DefaultResourceLimits()
	if limits.MaxPages <= 0 {
		limits.MaxPages = defaults.MaxPages
	}
	if limits.MaxMemoryBytes <= 0 {
		limits.MaxMemoryBytes = defaults.MaxMemoryBytes
	}
	if limits.MaxDiskBytes <= 0 {
		limits.MaxDiskBytes = defaults.MaxDiskBytes
	}
	if limits.MaxDownloadBytes <= 0 {
		limits.MaxDownloadBytes = defaults.MaxDownloadBytes
	}
	if limits.MaxLifetime <= 0 {
		limits.MaxLifetime = defaults.MaxLifetime
	}
	return limits
}

func newOpaqueID(prefix string) (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("profile runtime id: %w", err)
	}
	return prefix + "_" + hex.EncodeToString(raw[:]), nil
}

func ensureContained(root, path string) error {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	pathAbs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(rootAbs, pathAbs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return &RuntimeError{Class: FailureDenied, Op: "path", Msg: "data directory escapes runtime root"}
	}
	return nil
}

func cloneSession(session *RuntimeSession) *RuntimeSession {
	copy := *session
	copy.Pages = make(map[PageID]string, len(session.Pages))
	for id, target := range session.Pages {
		copy.Pages[id] = target
	}
	copy.Permissions = make(map[string][]string, len(session.Permissions))
	for origin, permissions := range session.Permissions {
		copy.Permissions[origin] = append([]string(nil), permissions...)
	}
	copy.Downloads = append([]DownloadRecord(nil), session.Downloads...)
	return &copy
}
