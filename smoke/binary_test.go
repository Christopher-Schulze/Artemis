package smoke

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// The executable is read-only for the lifetime of this test process.
var smokeBuild struct {
	once sync.Once
	dir  string
	path string
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if smokeBuild.dir != "" {
		if err := os.RemoveAll(smokeBuild.dir); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}
	os.Exit(code)
}

func buildRealSmokeArtemis(t *testing.T) string {
	t.Helper()
	smokeBuild.once.Do(func() {
		dir, err := os.MkdirTemp("", "artemis-smoke-test-build-*")
		if err != nil {
			smokeBuild.err = err
			return
		}
		smokeBuild.dir = dir
		smokeBuild.path = filepath.Join(dir, "artemis")
		command := newSmokeCommand(t.Context(), "go", "build", "-p=1", "-buildvcs=false", "-ldflags=-s -w", "-o", smokeBuild.path, "../cmd/artemis")
		if os.Getenv("GOMAXPROCS") != "1" {
			command.Env = append(os.Environ(), "GOMAXPROCS=2")
		}
		if output, err := command.CombinedOutput(); err != nil {
			smokeBuild.err = fmt.Errorf("build actual Artemis: %w: %s", err, output)
			return
		}
		smokeBuild.err = os.Chmod(smokeBuild.path, 0o500)
	})
	if smokeBuild.err != nil {
		t.Fatal(smokeBuild.err)
	}
	return smokeBuild.path
}

func TestSmokeBinarySnapshotAndMutationAdmission(t *testing.T) {
	shared := buildRealSmokeArtemis(t)
	binary := filepath.Join(t.TempDir(), "artemis")
	if err := copySmokeBinary(shared, binary); err != nil {
		t.Fatal(err)
	}
	runner := prepareEvidenceRunner(t, binary, t.TempDir())
	ownedDirectory := runner.binaryDir
	original := runner.binary
	file, err := os.OpenFile(binary, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := file.Write([]byte("test-owned source changed after immutable snapshot"))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		t.Fatal(err)
	}
	if err := runner.verifyBinary(); err != nil {
		t.Fatalf("caller mutation changed owned snapshot: %v", err)
	}
	actual, _, err := hashSmokeBinary(binary)
	if err != nil || actual == original.SHA256 {
		t.Fatalf("test failed to change actual source bytes: %v", err)
	}
	if digest, _, err := hashSmokeBinary(buildRealSmokeArtemis(t)); err != nil || digest != original.SHA256 {
		t.Fatalf("caller mutation changed shared build: %v", err)
	}
	sf, _ := loadSmokeLifecycle(t)
	sc, err := runner.RunAll(t.Context(), sf)
	if err != nil || sc.Binary != original || sc.Passed != 1 {
		t.Fatalf("frozen actual binary not tested: %+v %v", sc, err)
	}
	if _, err := os.Stat(ownedDirectory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary binary retained: %v", err)
	}
	if digest, _, err := hashSmokeBinary(binary); err != nil || digest != actual {
		t.Fatalf("cleanup altered caller binary: %v", err)
	}

	runner = prepareEvidenceRunner(t, binary, t.TempDir())
	if err := os.Chmod(runner.binPath, 0o700); err != nil {
		t.Fatal(err)
	}
	file, err = os.OpenFile(runner.binPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr = file.Write([]byte("owned binary corruption"))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		t.Fatal(err)
	}
	if owner, client, err := runner.startServe(t.Context()); err == nil || owner != nil || client != nil || len(runner.children) != 0 {
		t.Fatalf("mutated owned binary spawned: %v", err)
	}
}

func TestSmokeBinaryRejectedInputsLeaveNoOwnedDirectory(t *testing.T) {
	root := t.TempDir()
	nonExecutable := filepath.Join(root, "not-executable")
	if err := os.WriteFile(nonExecutable, []byte("invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	invalid := filepath.Join(root, "not-go-binary")
	if err := os.WriteFile(invalid, []byte("invalid"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(root, "missing"), root, nonExecutable, invalid} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			runner := NewRunner(RunnerConfig{ArtemisBinPath: path})
			if err := runner.BuildArtemis(t.Context()); err == nil {
				t.Fatal("invalid binary admitted")
			}
			if runner.binaryDir != "" || runner.binPath != "" || len(runner.children) != 0 {
				t.Fatalf("rejected preparation leaked owner: %+v", runner)
			}
		})
	}
}

func TestSmokeBinaryUnavailableVCSCannotClaimKnownCleanBuild(t *testing.T) {
	path := buildRealSmokeArtemis(t)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o500 || buildRealSmokeArtemis(t) != path {
		t.Fatalf("expected the same read-only test build: %s %v", path, err)
	}
	runner := prepareEvidenceRunner(t, path, t.TempDir())
	if runner.binary.CommitKnown || runner.binary.Commit != "" || runner.binary.ModifiedKnown || runner.binary.Modified || runner.binary.SHA256 == "" || runner.binary.Version == "" {
		t.Fatalf("unavailable VCS became fabricated clean identity: %+v", runner.binary)
	}
}
