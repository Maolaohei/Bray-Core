// Package netmon provides a small, dependency-free notification bus for
// network changes reported by an embedding application.
package netmon

import (
	"sync"
	"sync/atomic"
)

var (
	mu       sync.RWMutex
	nextID   uint64
	handlers = make(map[uint64]func())
	epoch    atomic.Uint64
)

// Epoch returns the number of Notify calls made so far. Callers can compare
// this value with a previously observed one to notice a network change even
// when they do not want to register a callback.
func Epoch() uint64 {
	return epoch.Load()
}

// Subscribe registers fn to be called on every Notify. The returned function
// unsubscribes fn and is safe to call more than once.
func Subscribe(fn func()) (cancel func()) {
	if fn == nil {
		return func() {}
	}

	mu.Lock()
	id := nextID
	nextID++
	handlers[id] = fn
	mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			mu.Lock()
			delete(handlers, id)
			mu.Unlock()
		})
	}
}

// Notify tells all subscribers that the host network has changed. Typical
// callers are Android ConnectivityManager.NetworkCallback and iOS
// NWPathMonitor. Callbacks run synchronously and must not block for long.
func Notify() {
	epoch.Add(1)

	mu.RLock()
	fns := make([]func(), 0, len(handlers))
	for _, fn := range handlers {
		fns = append(fns, fn)
	}
	mu.RUnlock()

	for _, fn := range fns {
		fn()
	}
}
