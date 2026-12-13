package service

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/vk"
)

const historicalJournalName = "vk-historical-edit.v1"

type historicalEdit struct {
	Operation     string
	Reason        string `json:",omitempty"`
	Hold          bool   `json:",omitempty"`
	Pair          domain.ChannelMapping
	Version       int
	Post, Comment int64
	Plan          json.RawMessage
	Edit          vk.WallEditState
}

func (historicalEdit) String() string   { return "VK historical edit (private details omitted)" }
func (historicalEdit) GoString() string { return "VK historical edit (private details omitted)" }

type historicalJournal struct {
	key  *DocumentJournal
	dir  *os.File
	path string
}

var errHistoricalBusy = errors.New("historical VK recovery already in progress")
var errHistoricalJournal = errors.New("cannot authenticate or persist historical VK edit; check session volume and vk-captcha.key")

// Все пары одного клиента используют общий каталог. Блокируем каталог, поскольку файл заменяется через rename.
func (j *DocumentJournal) lockHistorical() (*historicalJournal, error) {
	if j == nil {
		return nil, errHistoricalJournal
	}

	dir, err := os.Open(filepath.Dir(j.keyPath))
	if err != nil {
		return nil, errHistoricalJournal
	}

	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		dir.Close()

		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errHistoricalBusy
		}

		return nil, errHistoricalJournal
	}

	return &historicalJournal{key: j, dir: dir, path: filepath.Join(dir.Name(), historicalJournalName)}, nil
}

func (j *historicalJournal) read() (*historicalEdit, error) {
	data, err := os.ReadFile(j.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	box, keyErr := j.key.cipher()
	if err != nil || keyErr != nil || len(data) < box.NonceSize() {
		return nil, errHistoricalJournal
	}

	nonce := data[:box.NonceSize()]
	plain, err := box.Open(nil, nonce, data[len(nonce):], []byte(historicalJournalName))
	var entry historicalEdit
	if err != nil || json.Unmarshal(plain, &entry) != nil || entry.Operation == "" || entry.Edit.TokenHash == "" {
		return nil, errHistoricalJournal
	}

	return &entry, nil
}

func (j *historicalJournal) save(entry historicalEdit) error {
	box, err := j.key.cipher()
	if err != nil {
		return errHistoricalJournal
	}

	data, err := json.Marshal(entry)
	if err != nil {
		return errHistoricalJournal
	}

	nonce := make([]byte, box.NonceSize())
	rand.Read(nonce)
	sealed := box.Seal(nonce, nonce, data, []byte(historicalJournalName))
	f, err := os.CreateTemp(j.dir.Name(), ".vk-historical-*")
	if err != nil {
		return errHistoricalJournal
	}
	defer os.Remove(f.Name())

	_, err = f.Write(sealed)
	if errors.Join(err, f.Sync(), f.Close()) != nil || os.Rename(f.Name(), j.path) != nil || j.dir.Sync() != nil {
		return errHistoricalJournal
	}

	return nil
}

func (j *historicalJournal) clear() error {
	if os.Remove(j.path) != nil || j.dir.Sync() != nil {
		return errHistoricalJournal
	}

	return nil
}

var historicalOperationID = regexp.MustCompile(`^[A-Za-z0-9]{20,128}$`)

func (j *historicalJournal) archive(operation string) (*historicalJournal, error) {
	if !historicalOperationID.MatchString(operation) {
		return nil, errHistoricalJournal
	}

	return &historicalJournal{key: j.key, dir: j.dir, path: j.path + "." + operation}, nil
}

// Переносим только проверенную запись под общей блокировкой каталога.
func (j *historicalJournal) move(to *historicalJournal) error {
	if _, err := os.Lstat(to.path); !errors.Is(err, os.ErrNotExist) {
		return errHistoricalJournal
	}

	if os.Rename(j.path, to.path) != nil || j.dir.Sync() != nil {
		return errHistoricalJournal
	}

	return nil
}
