// Package identity persists the synthetic UniFi device and its session.
package identity

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unicode"
)

const (
	Model            = "UXGA6AA"
	CompanionModel   = "USWED37"
	AggregationModel = "USL8A"
	recordName       = "identity.json"
	lockName         = ".identity.lock"
	version          = 1
	recordLimit      = 4096
)

type Mode string

const (
	CBC Mode = "cbc"
	GCM Mode = "gcm"
)

type Session struct {
	Adopted        bool   `json:"adopted"`
	Key            string `json:"key,omitempty"`
	Mode           Mode   `json:"mode"`
	ConfigVersion  string `json:"config_version,omitempty"`
	VirtualWANSlot int    `json:"virtual_wan_slot,omitempty"`
}

type Record struct {
	Version   int     `json:"version"`
	MAC       string  `json:"mac"`
	Serial    string  `json:"serial"`
	Model     string  `json:"model"`
	InformURL string  `json:"inform_url"`
	Session   Session `json:"session"`
}

var (
	ErrInUse       = errors.New("identity state directory is already in use")
	ErrInvalid     = errors.New("identity state is invalid or unsupported")
	ErrBound       = errors.New("identity state is bound to a different inform endpoint")
	ErrCommit      = errors.New("could not commit identity state")
	ErrDurability  = errors.New("identity state replaced but directory sync failed")
	errUnavailable = errors.New("identity state directory or files are unavailable or insecure")
)

// Store holds the directory lock until Close. Do not copy a Store or log its
// Record, which contains the state credential and controller destination.
type Store struct {
	mu   sync.Mutex
	dir  *os.File
	lock *os.File
	data Record
}

// Open uses the already validated inform URL as the exact controller binding.
// It allocates a new identity only when no identity record exists.
func Open(dir, informURL string) (*Store, error) {
	return open(dir, informURL, Model, "")
}

// OpenCompanion locks a separate state directory for the Flex 2.5G 8 PoE.
func OpenCompanion(dir, informURL string) (*Store, error) {
	return OpenCompanionWithMAC(dir, informURL, "")
}

// ValidCompanionMAC accepts canonical nonzero Ethernet unicast addresses.
func ValidCompanionMAC(value string) bool {
	mac, err := net.ParseMAC(value)
	return err == nil && len(mac) == 6 && mac[0]&1 == 0 && value != "00:00:00:00:00:00" && mac.String() == value
}

func OpenCompanionWithMAC(dir, informURL, mac string) (*Store, error) {
	if mac != "" && !ValidCompanionMAC(mac) {
		return nil, ErrInvalid
	}
	return open(dir, informURL, CompanionModel, mac)
}

// OpenAggregation keeps the eight-port switch identity distinct from Flex.
func OpenAggregation(dir, informURL, mac string) (*Store, error) {
	if mac != "" && !ValidCompanionMAC(mac) {
		return nil, ErrInvalid
	}
	return open(dir, informURL, AggregationModel, mac)
}

func open(dir, informURL, model, explicitMAC string) (*Store, error) {
	if informURL == "" || len(informURL) > 2048 {
		return nil, ErrInvalid
	}
	directory, err := os.Open(dir)
	if err != nil {
		return nil, errUnavailable
	}
	info, err := directory.Stat()
	if err != nil || !info.IsDir() || !ownedByProcess(info) || info.Mode().Perm()&0o022 != 0 {
		directory.Close()
		return nil, errUnavailable
	}
	lock, err := openPrivate(filepath.Join(dir, lockName), syscall.O_CREAT|syscall.O_RDWR)
	if err != nil {
		directory.Close()
		return nil, errUnavailable
	}
	store := &Store{dir: directory, lock: lock}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		store.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrInUse
		}
		return nil, errUnavailable
	}
	record, err := readRecord(filepath.Join(dir, recordName), explicitMAC != "")
	if errors.Is(err, os.ErrNotExist) {
		record = newRecord(informURL, model)
		if explicitMAC != "" {
			record.MAC = explicitMAC
			record.Serial = strings.ReplaceAll(explicitMAC, ":", "")
		}
		err = store.replace(record)
	}
	if err != nil {
		store.Close()
		return nil, err
	}
	if record.Model != model {
		store.Close()
		return nil, ErrInvalid
	}
	if record.InformURL != informURL {
		store.Close()
		return nil, ErrBound
	}
	if explicitMAC != "" && record.MAC != explicitMAC {
		store.Close()
		return nil, errors.New("companion.mac does not match the saved Flex identity")
	}
	store.data = record
	return store, nil
}

func readRecord(path string, explicitCompanion bool) (Record, error) {
	file, err := openPrivate(path, syscall.O_RDONLY)
	if err != nil {
		return Record{}, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, recordLimit+1))
	if err != nil {
		return Record{}, errUnavailable
	}
	if len(data) > recordLimit {
		return Record{}, ErrInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var record Record
	if err := decoder.Decode(&record); err != nil || !record.valid(explicitCompanion) {
		return Record{}, ErrInvalid
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		return Record{}, ErrInvalid
	}
	return record, nil
}

func openPrivate(path string, flags int) (*os.File, error) {
	fd, err := syscall.Open(path, flags|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, errUnavailable
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !ownedByProcess(info) || info.Mode().Perm()&0o077 != 0 {
		file.Close()
		return nil, errUnavailable
	}
	return file, nil
}

func ownedByProcess(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}

func newRecord(informURL, model string) Record {
	var address [6]byte
	rand.Read(address[:])
	address[0] = (address[0] & 0xfc) | 2
	return Record{
		Version: version, MAC: net.HardwareAddr(address[:]).String(),
		Serial: hex.EncodeToString(address[:]), Model: model, InformURL: informURL,
		Session: Session{Mode: CBC},
	}
}

func (r Record) IsSwitch() bool {
	return r.Model == CompanionModel || r.Model == AggregationModel
}

func (r Record) valid(explicitCompanion bool) bool {
	mac, err := net.ParseMAC(r.MAC)
	return err == nil && len(mac) == 6 && (mac[0]&3 == 2 || (explicitCompanion && r.IsSwitch() && ValidCompanionMAC(r.MAC))) && mac.String() == r.MAC &&
		r.Serial == hex.EncodeToString(mac) && (r.Model == Model || r.IsSwitch()) && r.Version == version &&
		r.InformURL != "" && len(r.InformURL) <= 2048 && r.Session.valid() && (r.Model == Model || r.Session.VirtualWANSlot == 0)
}

func (s Session) valid() bool {
	if s.VirtualWANSlot < 0 || s.VirtualWANSlot > 7 || s.VirtualWANSlot != 0 && s.ConfigVersion == "" || len(s.ConfigVersion) > 128 || strings.ContainsFunc(s.ConfigVersion, unicode.IsControl) {
		return false
	}
	if !s.Adopted {
		return s.Mode == CBC && s.Key == "" && s.ConfigVersion == ""
	}
	if len(s.Key) != 32 || (s.Mode != CBC && s.Mode != GCM) {
		return false
	}
	_, err := hex.DecodeString(s.Key)
	return err == nil
}

// Current returns a snapshot of the last successfully replaced record.
func (s *Store) Current() Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data
}

// SaveSession updates only session fields. ErrDurability means the new record
// is visible and Current reflects it, but its survival after power loss is
// uncertain. Callers should stop and reopen before continuing the session.
func (s *Store) SaveSession(next Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock == nil {
		return errUnavailable
	}
	if !next.valid() || (s.data.Session.Adopted && !next.Adopted) {
		return ErrInvalid
	}
	record := s.data
	record.Session = next
	return s.replace(record)
}

func (s *Store) replace(record Record) error {
	dir := s.dir.Name()
	temporary, err := os.CreateTemp(dir, ".identity-*")
	if err != nil {
		return ErrCommit
	}
	defer os.Remove(temporary.Name())
	writeErr := json.NewEncoder(temporary).Encode(record)
	if writeErr == nil {
		writeErr = temporary.Sync()
	}
	closeErr := temporary.Close()
	if writeErr != nil || closeErr != nil || os.Rename(temporary.Name(), filepath.Join(dir, recordName)) != nil {
		return ErrCommit
	}
	s.data = record
	if err := s.dir.Sync(); err != nil {
		return ErrDurability
	}
	return nil
}

// Close releases the lock without removing the lock file. Removing the file
// would let another process create a different inode while a lock is held.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock == nil {
		return nil
	}
	lockErr := s.lock.Close()
	dirErr := s.dir.Close()
	s.lock = nil
	if lockErr != nil || dirErr != nil {
		return errUnavailable
	}
	return nil
}
