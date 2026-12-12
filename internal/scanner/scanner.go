package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kgantsov/synconik/internal/config"
	icnk_client "github.com/kgantsov/synconik/internal/iconik/client"
	"github.com/kgantsov/synconik/internal/store"
	"github.com/kgantsov/synconik/internal/uploader"
	"github.com/kgantsov/synconik/internal/usecase"
	"github.com/rs/zerolog/log"
)

// fileState records a file's size and mtime along with the wall-clock time we
// first observed that exact (size, mtime) pair. It is used to decide whether a
// file has stopped changing long enough to be safely uploaded.
type fileState struct {
	size      int64
	mtime     time.Time
	firstSeen time.Time
}

type Scanner struct {
	config         *config.Config
	UploadJobQueue chan uploader.Job

	store             store.Store
	client            icnk_client.Client
	collectionUseCase *usecase.CollectionUseCase
	reconcileUseCase  *usecase.ReconcileUseCase

	// stability tracks the (size, mtime, firstSeen) of files seen in the previous
	// scan so growing files can be held back until they quiesce. Only accessed
	// from Scan(), which never runs concurrently with itself.
	stability map[string]fileState

	// Scanner behaviour resolved once at startup from the Iconik storage settings
	// (the local FILE storage whose mount point is scanner.dir). scanEnabled and
	// readEnabled gate whether we scan at all; scanIgnore holds the "Ignore Files
	// Patterns" globs; scanIntervalSeconds is the "Scan Interval" (0 = fall back to
	// the configured interval).
	scanEnabled         bool
	readEnabled         bool
	scanIgnore          []string
	scanIntervalSeconds int

	wg   *sync.WaitGroup
	done chan bool
}

func NewScanner(
	config *config.Config,
	store store.Store,
	client icnk_client.Client,
	uploadJobQueue chan uploader.Job,
) (*Scanner, error) {
	if config.Scanner.Dir == "" {
		return nil, errors.New("scanner directory cannot be empty")
	}
	if config.Scanner.Interval <= 0 {
		return nil, errors.New("scanner interval must be positive")
	}
	var wg sync.WaitGroup

	s := &Scanner{
		config: config,
		client: client,
		store:  store,

		collectionUseCase: usecase.NewCollectionUseCase(config, client, store),
		reconcileUseCase:  usecase.NewReconcileUseCase(config, client, store),

		UploadJobQueue: uploadJobQueue,

		stability: make(map[string]fileState),

		// Default to scanning enabled until the storage settings are loaded, so a
		// transient Iconik error at startup doesn't silently disable the scanner.
		scanEnabled: true,
		readEnabled: true,

		wg:   &wg,
		done: make(chan bool),
	}

	s.loadStorageSettings()

	return s, nil
}

// loadStorageSettings reads the scanner-related flags from the Iconik storage
// once at startup. These live on the local (FILE method) storage whose mount
// point is scanner.dir: "Enable scanning" (scan), read access (read), "Ignore
// Files Patterns" (scan_ignore) and "Scan Interval" (scan_interval_seconds). On
// error we keep the permissive defaults so the daemon still scans.
func (s *Scanner) loadStorageSettings() {
	storage, err := s.client.GetStorage(context.Background(), s.config.Iconik.LocalStorageID)
	if err != nil {
		log.Error().
			Err(err).
			Str("service", "scanner").
			Msg("Error reading storage settings, using defaults")
		return
	}

	s.scanEnabled = storage.ScanEnabled()
	s.readEnabled = storage.ReadEnabled()
	s.scanIgnore = storage.ScanIgnore()
	s.scanIntervalSeconds = storage.ScanIntervalSeconds()

	log.Info().
		Str("service", "scanner").
		Bool("scan", s.scanEnabled).
		Bool("read", s.readEnabled).
		Int("scan_interval_seconds", s.scanIntervalSeconds).
		Strs("scan_ignore", s.scanIgnore).
		Msg("Loaded scanner settings from storage")
}

func (s *Scanner) start() {
	// Prefer the "Scan Interval" from the storage settings, falling back to the
	// configured interval when it is unset.
	interval := time.Duration(s.config.Scanner.Interval) * time.Second
	if s.scanIntervalSeconds > 0 {
		interval = time.Duration(s.scanIntervalSeconds) * time.Second
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			// Never start a pass while the previous one's uploads are still in
			// flight.
			//
			// A file is only recorded as synced once its transfer finishes, so
			// an overlapping pass re-walked the same tree and queued the same
			// files again — which is how one 25 MB frame reached the bucket
			// seven times. The store's upload claim is what makes a duplicate
			// impossible; this stops the pointless re-walking and re-queueing
			// that produced it in the first place.
			//
			// Waiting here rather than at the end of `Scan()` keeps `Scan()`
			// doing one job — queueing — so a caller can still drain the queue
			// after it returns. It also covers the initial pass that `Start()`
			// runs, without blocking `Start()` itself and holding up the rest
			// of the daemon through a long backfill.
			//
			// A backfill that outlasts the interval simply means fewer scans:
			// Go's ticker drops ticks while the receiver is busy rather than
			// queueing them up.
			s.wg.Wait()
			s.Scan()
		case <-s.done:
			log.Debug().Str("service", "scanner").Msg("Stopped the scanner")
			return
		}
	}
}

func (s *Scanner) Start() {
	// Start the scanner
	log.Debug().Str("service", "scanner").Msg("Starting the scanner")

	s.Scan()
	go s.start()
}

func (s *Scanner) Stop() {
	// Stop the scanner
	log.Debug().Str("service", "scanner").Msg("Stopping the scanner")

	s.wg.Wait()
	close(s.done)
}

func (s *Scanner) Scan() {
	// Honour the storage's "Enable scanning" and read-access flags (resolved once
	// at startup in loadStorageSettings).
	if !s.scanEnabled {
		log.Debug().Str("service", "scanner").Msg("Storage scan flag is off, skipping scan")
		return
	}
	if !s.readEnabled {
		log.Debug().Str("service", "scanner").Msg("Storage read flag is off, skipping scan")
		return
	}

	// Scan the folder
	fileCount := 0
	dirCount := 0

	now := time.Now()
	stabilityWindow := time.Duration(s.config.Scanner.StabilityWindow) * time.Second

	// seen collects the state of every file observed in this scan and becomes the
	// baseline for the next scan. Rebuilding it each pass also prunes entries for
	// files that have since been deleted.
	seen := make(map[string]fileState)

	err := filepath.Walk(s.config.Scanner.Dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		relativePath := strings.TrimPrefix(path, s.config.Scanner.Dir)

		// Skip hidden files/dirs (e.g. .DS_Store). For a hidden directory skip
		// its whole subtree; relativePath is empty only for the scan root itself,
		// which we never want to skip.
		if relativePath != "" && strings.HasPrefix(info.Name(), ".") {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		// Skip anything matching the storage's "Ignore Files Patterns". Ignored
		// directories skip their whole subtree.
		if relativePath != "" && matchesIgnore(s.scanIgnore, relativePath, info.Name()) {
			log.Debug().
				Str("service", "scanner").
				Str("path", relativePath).
				Msgf("Ignoring %s (matches scan_ignore)", info.Name())
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if info.IsDir() {
			dirCount++

			log.Info().
				Str("service", "scanner").
				Str("path", relativePath).
				Msgf("Found a directory %s", info.Name())

			err := s.collectionUseCase.CreateCollectionIfNotExists(relativePath, info)
			if err != nil {
				log.Error().Err(err).Str("service", "scanner").Msgf("Error creating collection")
			}
		} else {
			fileCount++
			log.Info().
				Str("service", "scanner").
				Str("path", relativePath).
				Msgf("Found a file %s", info.Name())

			// Carry forward firstSeen if the file's size and mtime are unchanged
			// since the previous scan; otherwise treat it as freshly changing.
			cur := fileState{size: info.Size(), mtime: info.ModTime(), firstSeen: now}
			if prev, ok := s.stability[relativePath]; ok &&
				prev.size == cur.size && prev.mtime.Equal(cur.mtime) {
				cur.firstSeen = prev.firstSeen
			}
			seen[relativePath] = cur

			// Hold back files that haven't been quiescent for the stability window;
			// they'll be reconsidered on the next scan once they settle.
			if stabilityWindow > 0 && now.Sub(cur.firstSeen) < stabilityWindow {
				log.Debug().
					Str("service", "scanner").
					Str("path", relativePath).
					Msgf("File %s still changing, deferring upload", info.Name())
				return nil
			}

			s.wg.Add(1)

			select {
			case s.UploadJobQueue <- uploader.Job{
				Payload: uploader.Payload{Path: relativePath, Info: info, WG: s.wg},
			}:
			case <-s.done:
				return filepath.SkipAll
			}
		}
		return nil
	})

	s.stability = seen

	if err != nil {
		log.Info().
			Str("service", "scanner").
			Err(err).
			Msgf("Error walking the path %q", s.config.Scanner.Dir)
	}

	log.Info().Str("service", "scanner").Msgf("Number of files in the folder: %d", fileCount)
	log.Info().Str("service", "scanner").Msgf("Number of directories in the folder: %d", dirCount)

	// After discovering new files, reconcile the store against disk to remove the
	// local file_set for any files that were deleted since the last scan.
	s.reconcileUseCase.ReconcileDeletions()
}

// matchesIgnore reports whether a file/dir should be skipped given the storage's
// "Ignore Files Patterns" globs. Each pattern (filepath.Match syntax, e.g.
// "*.arw", "media cache") is tested against both the entry's base name and its
// path relative to scanner.dir, so a pattern like "cache/*" can target nested
// entries. Matching is case-insensitive so a pattern like "*.arw" also catches
// the uppercase ".ARW" that cameras (e.g. Sony) write. Malformed patterns are
// ignored.
func matchesIgnore(patterns []string, relativePath, name string) bool {
	lowerName := strings.ToLower(name)
	lowerPath := strings.ToLower(relativePath)
	for _, p := range patterns {
		lowerPattern := strings.ToLower(p)
		if ok, _ := filepath.Match(lowerPattern, lowerName); ok {
			return true
		}
		if ok, _ := filepath.Match(lowerPattern, lowerPath); ok {
			return true
		}
	}
	return false
}
