package store

import (
	"fmt"
	"strings"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/kgantsov/synconik/internal/entity"
	"github.com/rs/zerolog/log"
)

const (
	FILES_BUCKET = "files"
	// Uploads in progress. Separate from FILES_BUCKET because a claim is not a
	// record of a synced file: it is deliberately short-lived, and it is wiped
	// at startup while the files bucket never is.
	CLAIMS_BUCKET = "claims"
)

type BadgerStore struct {
	db *badger.DB
}

// not found error
var ErrFileNotFound = fmt.Errorf("file not found")

func NewBadgerStore(dir string) (*BadgerStore, error) {
	opts := badger.DefaultOptions(dir)
	db, err := badger.Open(opts)
	if err != nil {
		return nil, err
	}
	return &BadgerStore{db: db}, nil
}

// Close closes the BadgerStore instance
func (s *BadgerStore) Close() error {
	return s.db.Close()
}

// Set sets a key-value pair in the specified bucket
func (s *BadgerStore) Set(bucket, key string, value []byte) error {
	return s.db.Update(func(txn *badger.Txn) error {
		return txn.Set(getKey(bucket, key), value)
	})
}

// Get retrieves a value for a given key in the specified bucket
func (s *BadgerStore) Get(bucket, key string) ([]byte, error) {
	var valCopy []byte
	err := s.db.View(func(txn *badger.Txn) error {
		item, err := txn.Get(getKey(bucket, key))
		if err != nil {
			return err
		}
		valCopy, err = item.ValueCopy(nil)
		return err
	})
	return valCopy, err
}

// Delete removes a key-value pair from the specified bucket
func (s *BadgerStore) Delete(bucket, key string) error {
	return s.db.Update(func(txn *badger.Txn) error {
		return txn.Delete(getKey(bucket, key))
	})
}

func (s *BadgerStore) ExistsFile(path string) (bool, error) {
	_, err := s.Get(FILES_BUCKET, path)
	if err == badger.ErrKeyNotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *BadgerStore) GetFile(path string) (*entity.File, error) {
	data, err := s.Get(FILES_BUCKET, path)
	if err != nil {
		if err == badger.ErrKeyNotFound {
			return nil, ErrFileNotFound
		}
		return nil, err
	}

	file := &entity.File{}
	if err := file.Unmarshal(data); err != nil {
		return nil, err
	}

	return file, nil
}

func (s *BadgerStore) SaveFile(path string, file *entity.File) error {
	log.Debug().Str("service", "store").Msgf("Saving file %s", path)

	data, err := file.Marshal()
	if err != nil {
		return err
	}

	return s.Set(FILES_BUCKET, path, data)
}

func (s *BadgerStore) DeleteFile(path string) error {
	return s.Delete(FILES_BUCKET, path)
}

// ClaimFile takes the upload claim for `path` if it is free.
//
// Read and write happen in one `Update` transaction so two workers cannot both
// see it free. Badger detects write conflicts between concurrent transactions,
// and a conflict means the other caller got there first — which is a lost
// race, not an error.
func (s *BadgerStore) ClaimFile(path string) (bool, error) {
	claimed := false
	err := s.db.Update(func(txn *badger.Txn) error {
		key := getKey(CLAIMS_BUCKET, path)
		_, err := txn.Get(key)
		if err == nil {
			// Already claimed by someone else.
			return nil
		}
		if err != badger.ErrKeyNotFound {
			return err
		}
		claimed = true
		// The value is only ever read by a human looking at the database.
		return txn.Set(key, []byte(time.Now().UTC().Format(time.RFC3339)))
	})
	if err == badger.ErrConflict {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return claimed, nil
}

func (s *BadgerStore) ReleaseFile(path string) error {
	return s.Delete(CLAIMS_BUCKET, path)
}

// ClearClaims removes every claim.
func (s *BadgerStore) ClearClaims() error {
	prefix := []byte(fmt.Sprintf("%s:", CLAIMS_BUCKET))

	var keys [][]byte
	err := s.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		// Keys only: the values are timestamps nothing reads.
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()

		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			keys = append(keys, it.Item().KeyCopy(nil))
		}
		return nil
	})
	if err != nil {
		return err
	}

	// Deleted outside the iteration: Badger forbids writing through a read-only
	// transaction, and an iterator in an Update txn does not see its own writes.
	for _, key := range keys {
		if err := s.db.Update(func(txn *badger.Txn) error {
			return txn.Delete(key)
		}); err != nil {
			return err
		}
	}
	if len(keys) > 0 {
		log.Info().
			Str("service", "store").
			Msgf("Cleared %d stale upload claim(s) left by a previous run", len(keys))
	}
	return nil
}

// ListFiles iterates the files bucket and returns every stored file with its
// relative path key.
func (s *BadgerStore) ListFiles() ([]FileEntry, error) {
	var entries []FileEntry
	prefix := []byte(fmt.Sprintf("%s:", FILES_BUCKET))

	err := s.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()

		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			item := it.Item()
			path := strings.TrimPrefix(string(item.Key()), string(prefix))

			val, err := item.ValueCopy(nil)
			if err != nil {
				return err
			}

			file := &entity.File{}
			if err := file.Unmarshal(val); err != nil {
				return err
			}

			entries = append(entries, FileEntry{Path: path, File: file})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return entries, nil
}

// getKey generates the key with the bucket prefix
func getKey(bucket, key string) []byte {
	return []byte(fmt.Sprintf("%s:%s", bucket, key))
}
