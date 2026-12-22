package identity

import (
	"encoding/hex"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	informURL = "http://192.0.2.10:8080/inform"
	testKey   = "00112233445566778899aabbccddeeff"
)

func TestIdentityAndSessionSurviveReopen(t *testing.T) {
	dir := privateStateDir(t)
	store := openTestStore(t, dir)
	initial := store.Current()
	mac, err := net.ParseMAC(initial.MAC)
	if err != nil || len(mac) != 6 || mac[0]&3 != 2 || initial.Serial != hex.EncodeToString(mac) ||
		initial.Model != Model || initial.Version != version || initial.Session != (Session{Mode: CBC}) {
		t.Fatal("invalid initial device identity or session")
	}
	for _, name := range []string{recordName, lockName} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s is not owner-only", name)
		}
	}
	adopted := Session{Adopted: true, Key: testKey, Mode: GCM, ConfigVersion: "test-version"}
	if err := store.SaveSession(adopted); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openTestStore(t, dir)
	initial.Session = adopted
	if store.Current() != initial {
		t.Fatal("identity or session changed across reopen")
	}
}

func TestContendedAndMismatchedOpenPreservesIdentity(t *testing.T) {
	dir := privateStateDir(t)
	store := openTestStore(t, dir)
	initial := store.Current()
	assertOpenError(t, dir, informURL, ErrInUse)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	assertOpenError(t, dir, "https://another-controller.example/inform", ErrBound)
	if openTestStore(t, dir).Current() != initial {
		t.Fatal("an unsuccessful open changed identity state")
	}
}

func TestGatewayAndCompanionRejectEachOthersState(t *testing.T) {
	for _, test := range []struct {
		name      string
		write     func(string, string) (*Store, error)
		incorrect func(string, string) (*Store, error)
	}{
		{"gateway", Open, OpenCompanion},
		{"companion", OpenCompanion, Open},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := privateStateDir(t)
			store, err := test.write(dir, informURL)
			if err != nil {
				t.Fatal(err)
			}
			original := store.Current()
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if wrong, err := test.incorrect(dir, informURL); !errors.Is(err, ErrInvalid) {
				if wrong != nil {
					_ = wrong.Close()
				}
				t.Fatalf("wrong model open = %v", err)
			}
			store, err = test.write(dir, informURL)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if store.Current() != original {
				t.Fatal("wrong model open replaced persisted state")
			}
		})
	}
}

func TestBadRecordFailsWithoutReplacementOrDisclosure(t *testing.T) {
	const marker = "private-state-marker"
	tests := []struct {
		name string
		body string
		mode os.FileMode
		want error
	}{
		{"corrupt", "{" + marker, 0o600, ErrInvalid},
		{"unsupported version", `{"version":2}`, 0o600, ErrInvalid},
		{"size limit", strings.Repeat("x", recordLimit+1), 0o600, ErrInvalid},
		{"insecure permissions", marker, 0o644, errUnavailable},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := privateStateDir(t)
			path := filepath.Join(dir, recordName)
			if err := os.WriteFile(path, []byte(test.body), test.mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, test.mode); err != nil {
				t.Fatal(err)
			}
			err := assertOpenError(t, dir, informURL, test.want)
			if strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), informURL) {
				t.Fatal("open error disclosed private state")
			}
			body, err := os.ReadFile(path)
			if err != nil || string(body) != test.body {
				t.Fatal("bad state was replaced")
			}
		})
	}
}

func TestSaveRejectsResetAndInvalidSession(t *testing.T) {
	dir := privateStateDir(t)
	store := openTestStore(t, dir)
	adopted := Session{Adopted: true, Key: testKey, Mode: CBC}
	if err := store.SaveSession(adopted); err != nil {
		t.Fatal(err)
	}
	initial := store.Current()
	for _, next := range []Session{
		{Mode: CBC},
		{Adopted: true, Mode: GCM, Key: "private-key-marker"},
		{Adopted: true, Mode: "invalid", Key: testKey},
		{Adopted: true, Mode: CBC, Key: testKey, ConfigVersion: "invalid\nversion"},
	} {
		err := store.SaveSession(next)
		if !errors.Is(err, ErrInvalid) || (next.Key != "" && strings.Contains(err.Error(), next.Key)) {
			t.Fatal("invalid session was accepted or disclosed")
		}
	}
	onDisk, err := readRecord(filepath.Join(dir, recordName), false)
	if err != nil || store.Current() != initial || onDisk != initial {
		t.Fatal("rejected session replaced the previous record")
	}
}

func TestFailedReplacementDoesNotChangePreviousSession(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store := openTestStore(t, dir)
	initial := store.Current()
	moved := filepath.Join(parent, "moved")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSession(Session{Adopted: true, Key: testKey, Mode: GCM}); !errors.Is(err, ErrCommit) {
		t.Fatal("missing write destination did not fail before commit")
	}
	onDisk, err := readRecord(filepath.Join(moved, recordName), false)
	if err != nil || store.Current() != initial || onDisk != initial {
		t.Fatal("failed session write changed the previous state")
	}
}

func TestDirectorySyncFailureReflectsVisibleReplacement(t *testing.T) {
	dir := privateStateDir(t)
	store := openTestStore(t, dir)
	if err := store.dir.Close(); err != nil {
		t.Fatal(err)
	}
	adopted := Session{Adopted: true, Key: testKey, Mode: GCM}
	if err := store.SaveSession(adopted); !errors.Is(err, ErrDurability) {
		t.Fatalf("directory sync error = %v, want distinct durability error", err)
	}
	onDisk, err := readRecord(filepath.Join(dir, recordName), false)
	if err != nil || store.Current().Session != adopted || onDisk.Session != adopted {
		t.Fatal("store did not report the visible replacement after directory sync failure")
	}
}

func TestOpenRejectsGroupWritableStateDir(t *testing.T) {
	dir := privateStateDir(t)
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	assertOpenError(t, dir, informURL, errUnavailable)
}

func TestOpenRejectsSymlinkedStateFiles(t *testing.T) {
	for _, name := range []string{recordName, lockName} {
		t.Run(name, func(t *testing.T) {
			dir := privateStateDir(t)
			missing := filepath.Join(dir, "missing")
			if err := os.Symlink(missing, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
			assertOpenError(t, dir, informURL, errUnavailable)
			if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("opening a symlink created its target")
			}
		})
	}
}

func assertOpenError(t *testing.T, dir, endpoint string, want error) error {
	t.Helper()
	store, err := Open(dir, endpoint)
	if store != nil {
		store.Close()
	}
	if store != nil || !errors.Is(err, want) {
		t.Fatalf("open error = %v, want %v", err, want)
	}
	return err
}

func privateStateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func openTestStore(t *testing.T, dir string) *Store {
	t.Helper()
	store, err := Open(dir, informURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestAggregationIdentityIsolation(t *testing.T) {
	dir := t.TempDir()
	const url = "http://192.0.2.10:8080/inform"
	s, err := OpenAggregation(dir, url, "")
	if err != nil {
		t.Fatal(err)
	}
	mac := s.Current().MAC
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenCompanion(dir, url); err == nil {
		f.Close()
		t.Fatal("Flex accepted Aggregation state")
	}
	s, err = OpenAggregation(dir, url, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Current().MAC != mac || s.Current().Model != AggregationModel {
		t.Fatal("identity changed")
	}
}
