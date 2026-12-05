package vfs

import "sync/atomic"

// auxEntry associates an owner with a value attached to a node.
//
// An entry is immutable once published. A node with one owner points at that
// owner's entry, so the common case is one 32 byte object per node. A node
// with several owners points at an entry whose owner is auxMany and whose
// value is the []auxEntry of those owners.
type auxEntry struct {
	owner, value any
}

// auxMany is the owner of the entry that holds the entries of several owners.
type auxMany struct{}

// aux holds auxiliary values attached to a node, keyed by owner.
//
// It is embedded in Dir and File to provide the Aux, LoadOrStoreAux,
// SetAux, Sys and SetSys methods of the Node interface.
//
// Reads are lock free. Writes publish a new immutable entry, copying
// the entry list when there are several owners, which is assumed to be
// very short.
type aux struct {
	entries atomic.Pointer[auxEntry]
}

// sysOwner is the owner Sys and SetSys attach their value under.
type sysOwner struct{}

// lookupAux returns the value e holds for owner, or nil if there is none.
func lookupAux(e *auxEntry, owner any) any {
	if e == nil {
		return nil
	}
	if _, many := e.owner.(auxMany); !many {
		if e.owner == owner {
			return e.value
		}
		return nil
	}
	for _, entry := range e.value.([]auxEntry) {
		if entry.owner == owner {
			return entry.value
		}
	}
	return nil
}

// listAux returns the entries e holds. The result must not be modified.
func listAux(e *auxEntry) []auxEntry {
	if e == nil {
		return nil
	}
	if _, many := e.owner.(auxMany); many {
		return e.value.([]auxEntry)
	}
	return []auxEntry{*e}
}

// publishAux returns the entry to publish for entries, or nil if entries is
// empty. It keeps entries when there are several, so the caller must not
// modify it afterwards.
func publishAux(entries []auxEntry) *auxEntry {
	switch len(entries) {
	case 0:
		return nil
	case 1:
		single := entries[0]
		return &single
	}
	return &auxEntry{owner: auxMany{}, value: entries}
}

// Aux returns the value attached to the node for owner, or nil if
// none is attached.
func (a *aux) Aux(owner any) any {
	return lookupAux(a.entries.Load(), owner)
}

// LoadOrStoreAux returns the existing value for owner if present.
// Otherwise it attaches and returns value. The loaded result reports
// whether the existing value was returned. A nil value is not attached.
func (a *aux) LoadOrStoreAux(owner, value any) (actual any, loaded bool) {
	for {
		old := a.entries.Load()
		if existing := lookupAux(old, owner); existing != nil {
			return existing, true
		}
		if value == nil {
			return nil, false
		}
		var next *auxEntry
		if old == nil {
			next = &auxEntry{owner: owner, value: value}
		} else {
			oldEntries := listAux(old)
			entries := make([]auxEntry, len(oldEntries), len(oldEntries)+1)
			copy(entries, oldEntries)
			entries = append(entries, auxEntry{owner: owner, value: value})
			next = publishAux(entries)
		}
		if a.entries.CompareAndSwap(old, next) {
			return value, false
		}
	}
}

// SetAux attaches value to the node for owner, replacing any value
// owner attached before. Attaching nil removes owner's value.
//
// Values attached by different owners are independent, so multiple
// users of a shared VFS do not conflict. Owner must be comparable and
// unique to the user - a pointer to the user's filesystem struct is a
// good choice.
func (a *aux) SetAux(owner, value any) {
	for {
		old := a.entries.Load()
		oldEntries := listAux(old)
		entries := make([]auxEntry, 0, len(oldEntries)+1)
		for _, entry := range oldEntries {
			if entry.owner != owner {
				entries = append(entries, entry)
			}
		}
		if value != nil {
			entries = append(entries, auxEntry{owner: owner, value: value})
		}
		if a.entries.CompareAndSwap(old, publishAux(entries)) {
			return
		}
	}
}

// Sys returns the value set with SetSys (can be nil) - satisfies
// os.FileInfo.
//
// This is what callers reading the node through os.FileInfo (e.g. the
// NFS server library) will see. It is reserved for users which need
// to control that; users caching their own data on the node should
// use Aux and SetAux instead. As the VFS may be shared, the value
// stored here should be derived from the node alone so that all users
// store the same value.
func (a *aux) Sys() any {
	return a.Aux(sysOwner{})
}

// SetSys sets the value returned by Sys - see Sys for the contract.
func (a *aux) SetSys(x any) {
	a.SetAux(sysOwner{}, x)
}
