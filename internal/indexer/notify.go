package indexer

import (
	"sync"

	"github.com/coma-toast/dragonfly/internal/cache"
	"github.com/coma-toast/dragonfly/internal/realtime"
)

var (
	commitHooksMu sync.RWMutex
	commitHooks   []func(projectPath string)

	fileHooksMu sync.RWMutex
	fileHooks   []func(filePath, projectPath string, removed bool)
)

// RegisterCommitHook registers an optional callback invoked asynchronously after an index commit.
func RegisterCommitHook(fn func(projectPath string)) {
	if fn == nil {
		return
	}
	commitHooksMu.Lock()
	commitHooks = append(commitHooks, fn)
	commitHooksMu.Unlock()
}

// RegisterFileHook registers an optional callback invoked asynchronously after a file is indexed or purged.
func RegisterFileHook(fn func(filePath, projectPath string, removed bool)) {
	if fn == nil {
		return
	}
	fileHooksMu.Lock()
	fileHooks = append(fileHooks, fn)
	fileHooksMu.Unlock()
}

// NotifyFileCommitted invokes registered file hooks asynchronously.
func NotifyFileCommitted(filePath, projectPath string, removed bool) {
	fileHooksMu.RLock()
	hooks := append([]func(string, string, bool){}, fileHooks...)
	fileHooksMu.RUnlock()
	for _, fn := range hooks {
		go fn(filePath, projectPath, removed)
	}
}

// notifyIndexCommitted runs after every committed change to projectPath's index:
// cached search candidates for any scope containing it are dropped before anyone can
// be served rankings that predate the commit, then the dashboard is told.
func notifyIndexCommitted(projectPath string) {
	cache.Candidates.ClearProject(projectPath)
	realtime.Notify(realtime.IndexCommitted)

	commitHooksMu.RLock()
	hooks := append([]func(string){}, commitHooks...)
	commitHooksMu.RUnlock()
	for _, fn := range hooks {
		go fn(projectPath)
	}
}

// NotifyIndexCommittedForTest triggers notifyIndexCommitted from external package tests.
func NotifyIndexCommittedForTest(projectPath string) {
	notifyIndexCommitted(projectPath)
}
