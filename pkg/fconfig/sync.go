package fconfig

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type SyncOptions struct {
	Roots    []string
	Prune    bool
	Workers  int
	Progress func(processed, total int)
}

type RepoMetadata struct {
	ID        string
	Path      string
	RemoteURL string
}

type (
	Finder    func(roots ...string) ([]string, error)
	Inspector func(path string) (RepoMetadata, error)
)

// ErrSkipRepository is returned by an Inspector for a repository that cannot
// be cataloged, such as one without an origin remote. Sync reports no error for
// it and keeps any catalog locations already recorded at its path.
var ErrSkipRepository = errors.New("repository cannot be cataloged")

// ErrInspectionFailed is joined with the inspection errors that SyncCatalog
// returns after updating the catalog from every repository it could inspect.
// Catalog locations at the failed paths are kept, even with Prune.
var ErrInspectionFailed = errors.New("some repositories could not be inspected")

func SyncCatalog(
	ctx context.Context,
	catalog *Catalog,
	opts SyncOptions,
	find Finder,
	inspect Inspector,
	now time.Time,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	scannedRoots := normalizePaths(opts.Roots)
	paths, err := find(scannedRoots...)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	progress := synchronizedProgressReporter(opts.Progress)
	reportSyncProgress(progress, 0, len(paths))

	repos, err := inspectRepos(ctx, paths, inspect, opts.Workers, progress)
	if err != nil {
		return err
	}

	for _, root := range scannedRoots {
		catalog.UpsertRoot(root, now)
	}

	repoIndex := make(map[string]int, len(catalog.Repos))
	for i := range catalog.Repos {
		repoIndex[catalog.Repos[i].ID] = i
	}

	seen := make(map[string]map[string]struct{}, len(paths))
	uninspectedPaths := make(map[string]struct{})

	for _, repo := range repos {
		if !repo.OK {
			uninspectedPaths[filepath.Clean(repo.Path)] = struct{}{}
			continue
		}

		discoveredPath := repo.Path
		repoMetadata := repo.Metadata
		repoPath := filepath.Clean(repo.Path)
		if repoPath == "." || repoPath == "" {
			repoPath = filepath.Clean(discoveredPath)
		}

		upsertRepoEntry(catalog, repoIndex, RepoEntry{
			ID:        repoMetadata.ID,
			RemoteURL: repoMetadata.RemoteURL,
			Locations: []RepoLocation{
				{
					Path:       repoPath,
					LastSeenAt: now,
				},
			},
		})

		repoSeen := seen[repoMetadata.ID]
		if repoSeen == nil {
			repoSeen = make(map[string]struct{})
			seen[repoMetadata.ID] = repoSeen
		}
		repoSeen[repoPath] = struct{}{}
	}

	if opts.Prune {
		keepUninspectedLocations(catalog, uninspectedPaths, seen)
		catalog.PruneLocationsUnderRoots(scannedRoots, seen)
	}
	sort.Slice(catalog.Repos, func(i, j int) bool {
		return catalog.Repos[i].ID < catalog.Repos[j].ID
	})

	return inspectionErrors(repos)
}

// keepUninspectedLocations marks catalog locations at paths that failed or were
// skipped as seen, so pruning treats them as unknown rather than absent. A
// damaged .git/config, for one, reads as a repository without an origin remote.
func keepUninspectedLocations(catalog *Catalog, uninspectedPaths map[string]struct{}, seen map[string]map[string]struct{}) {
	for _, repo := range catalog.Repos {
		for _, location := range repo.Locations {
			path := filepath.Clean(location.Path)
			if _, uninspected := uninspectedPaths[path]; !uninspected {
				continue
			}
			if seen[repo.ID] == nil {
				seen[repo.ID] = make(map[string]struct{})
			}
			seen[repo.ID][path] = struct{}{}
		}
	}
}

type inspectedRepo struct {
	Path     string
	Metadata RepoMetadata
	OK       bool
	Err      error
}

func inspectRepos(
	ctx context.Context,
	paths []string,
	inspect Inspector,
	workers int,
	progress func(processed, total int),
) ([]inspectedRepo, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	results := make([]inspectedRepo, len(paths))
	if len(paths) == 0 {
		return results, ctx.Err()
	}

	workerCount := normalizedSyncWorkerCount(workers, len(paths))
	if workerCount == 1 {
		for i, path := range paths {
			if err := ctx.Err(); err != nil {
				return nil, err
			}

			results[i] = inspectRepoPath(path, inspect)

			reportSyncProgress(progress, i+1, len(paths))
		}

		return results, ctx.Err()
	}

	var processed atomic.Int64
	jobs := make(chan int)
	var wg sync.WaitGroup
	wg.Add(workerCount)

	for i := 0; i < workerCount; i++ {
		go func() {
			defer wg.Done()

			for i := range jobs {
				path := paths[i]
				results[i] = inspectRepoPath(path, inspect)

				reportSyncProgress(progress, int(processed.Add(1)), len(paths))

				if ctx.Err() != nil {
					return
				}
			}
		}()
	}

	for i := range paths {
		select {
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return nil, ctx.Err()
		case jobs <- i:
		}
	}
	close(jobs)
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return results, nil
}

func inspectRepoPath(path string, inspect Inspector) inspectedRepo {
	repo, err := inspect(path)
	if errors.Is(err, ErrSkipRepository) {
		return inspectedRepo{Path: path}
	}
	if err != nil {
		return inspectedRepo{
			Path: path,
			Err:  fmt.Errorf("inspect repository %q: %w", path, err),
		}
	}
	if repo.ID == "" {
		return inspectedRepo{
			Path: path,
			Err:  fmt.Errorf("inspect repository %q: empty repository ID", path),
		}
	}

	return inspectedRepo{
		Path:     path,
		Metadata: repo,
		OK:       true,
	}
}

func inspectionErrors(repos []inspectedRepo) error {
	failures := make([]inspectedRepo, 0)
	for _, repo := range repos {
		if repo.Err != nil {
			failures = append(failures, repo)
		}
	}
	if len(failures) == 0 {
		return nil
	}

	sort.Slice(failures, func(i, j int) bool {
		return failures[i].Path < failures[j].Path
	})

	errs := make([]error, 0, len(failures)+1)
	errs = append(errs, ErrInspectionFailed)
	for _, failure := range failures {
		errs = append(errs, failure.Err)
	}

	return errors.Join(errs...)
}

func normalizedSyncWorkerCount(workers, total int) int {
	if total <= 1 {
		return total
	}
	if workers <= 0 {
		workers = 1
	}
	if workers > total {
		return total
	}

	return workers
}

func reportSyncProgress(progress func(processed, total int), processed, total int) {
	if progress == nil {
		return
	}

	progress(processed, total)
}

func synchronizedProgressReporter(progress func(processed, total int)) func(processed, total int) {
	if progress == nil {
		return nil
	}

	var mu sync.Mutex
	return func(processed, total int) {
		mu.Lock()
		defer mu.Unlock()
		progress(processed, total)
	}
}

func upsertRepoEntry(catalog *Catalog, repoIndex map[string]int, entry RepoEntry) {
	entry = normalizeRepoEntry(entry)

	if i, ok := repoIndex[entry.ID]; ok {
		updated := catalog.Repos[i]
		if entry.RemoteURL != "" {
			updated.RemoteURL = entry.RemoteURL
		}
		if len(entry.Tags) > 0 {
			updated.Tags = append([]string{}, entry.Tags...)
		}
		updated.Locations = mergeLocations(updated.Locations, entry.Locations)
		catalog.Repos[i] = normalizeRepoEntry(updated)
		return
	}

	if entry.Tags == nil {
		entry.Tags = []string{}
	}

	catalog.Repos = append(catalog.Repos, normalizeRepoEntry(entry))
	repoIndex[entry.ID] = len(catalog.Repos) - 1
}

func normalizePaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))

	for _, path := range paths {
		path = filepath.Clean(path)
		if path == "." || path == "" {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		out = append(out, path)
	}

	return out
}

func isPathUnderAnyRoot(path string, roots []string) bool {
	for _, root := range roots {
		if isPathUnderRoot(path, root) {
			return true
		}
	}
	return false
}

func isPathUnderRoot(path, root string) bool {
	path = filepath.Clean(path)
	root = filepath.Clean(root)

	if path == root {
		return true
	}

	if root == string(filepath.Separator) {
		return true
	}

	sepRoot := root + string(filepath.Separator)
	return strings.HasPrefix(path, sepRoot)
}
