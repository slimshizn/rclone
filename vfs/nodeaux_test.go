package vfs

import (
	"fmt"
	"math/rand"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAux(t *testing.T) {
	var a aux
	owner1, owner2 := new(int), new(int)

	// Nothing attached yet
	assert.Nil(t, a.Aux(owner1))
	assert.Nil(t, a.Sys())

	// Values attached by different owners are independent even if
	// they have different types
	a.SetAux(owner1, "potato")
	a.SetAux(owner2, 2)
	assert.Equal(t, "potato", a.Aux(owner1))
	assert.Equal(t, 2, a.Aux(owner2))

	// Replace a value
	a.SetAux(owner1, "sausage")
	assert.Equal(t, "sausage", a.Aux(owner1))

	// Remove a value
	a.SetAux(owner1, nil)
	assert.Nil(t, a.Aux(owner1))
	assert.Equal(t, 2, a.Aux(owner2))

	// Sys is independent of the other owners
	assert.Nil(t, a.Sys())
	a.SetSys(42)
	assert.Equal(t, 42, a.Sys())
	assert.Equal(t, 2, a.Aux(owner2))

	// Changing the type of the value stored must not panic
	a.SetSys("42")
	assert.Equal(t, "42", a.Sys())

	// Remove the remaining values
	a.SetSys(nil)
	a.SetAux(owner2, nil)
	assert.Nil(t, a.entries.Load())
}

func TestAuxLoadOrStore(t *testing.T) {
	var a aux
	owner := new(int)
	otherOwner := new(int)
	a.SetAux(otherOwner, "other")
	values := []any{"first", "second"}
	actual := make([]any, len(values))
	loaded := make([]bool, len(values))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, value := range values {
		wg.Go(func() {
			<-start
			actual[i], loaded[i] = a.LoadOrStoreAux(owner, value)
		})
	}
	close(start)
	wg.Wait()

	assert.Equal(t, actual[0], actual[1])
	assert.Equal(t, 1, countTrue(loaded), "exactly one caller should load the stored value")
	assert.Equal(t, actual[0], a.Aux(owner))
	assert.Equal(t, "other", a.Aux(otherOwner))

	nilOwner := new(int)
	actualNil, loadedNil := a.LoadOrStoreAux(nilOwner, nil)
	assert.Nil(t, actualNil)
	assert.False(t, loadedNil)
	assert.Nil(t, a.Aux(nilOwner))
}

func countTrue(values []bool) int {
	count := 0
	for _, value := range values {
		if value {
			count++
		}
	}
	return count
}

func TestAuxConcurrent(t *testing.T) {
	const (
		owners     = 4
		iterations = 100
	)
	var (
		a  aux
		wg sync.WaitGroup
	)
	for i := range owners {
		wg.Go(func() {
			owner := &i
			for j := range iterations {
				value := fmt.Sprintf("%d-%d", i, j)
				a.SetAux(owner, value)
				assert.Equal(t, value, a.Aux(owner))
			}
		})
	}
	wg.Wait()
}

// TestAuxModel applies random operations to an aux and to a map and checks
// that every owner reads the same value from both, whatever the number of
// owners attached.
func TestAuxModel(t *testing.T) {
	owners := make([]any, 5)
	for i := range owners {
		owners[i] = new(int)
	}
	owners = append(owners, sysOwner{})
	rng := rand.New(rand.NewSource(1))
	for round := range 200 {
		var a aux
		model := map[any]any{}
		for step := range 40 {
			owner := owners[rng.Intn(len(owners))]
			var value any
			if rng.Intn(4) != 0 {
				value = fmt.Sprintf("%d-%d", round, step)
			}
			switch rng.Intn(2) {
			case 0:
				a.SetAux(owner, value)
				if value == nil {
					delete(model, owner)
				} else {
					model[owner] = value
				}
			case 1:
				actual, loaded := a.LoadOrStoreAux(owner, value)
				existing, ok := model[owner]
				switch {
				case ok:
					assert.True(t, loaded)
					assert.Equal(t, existing, actual)
				case value == nil:
					assert.False(t, loaded)
					assert.Nil(t, actual)
				default:
					assert.False(t, loaded)
					assert.Equal(t, value, actual)
					model[owner] = value
				}
			}
			for _, o := range owners {
				assert.Equal(t, model[o], a.Aux(o), "round %d step %d", round, step)
			}
			assert.Equal(t, model[sysOwner{}], a.Sys())
			if len(model) == 0 {
				assert.Nil(t, a.entries.Load(), "an empty aux holds no entry")
			}
		}
	}
}

// TestAuxConcurrentOwners has owners attach, read, replace and remove their
// values while other owners do the same. Every owner must always read back
// its own value and never another owner's.
func TestAuxConcurrentOwners(t *testing.T) {
	const (
		owners     = 8
		iterations = 500
	)
	var (
		a  aux
		wg sync.WaitGroup
	)
	for i := range owners {
		wg.Go(func() {
			owner := new(int)
			for j := range iterations {
				value := fmt.Sprintf("%d-%d", i, j)
				actual, loaded := a.LoadOrStoreAux(owner, value)
				if loaded {
					// Only this goroutine uses owner, so a loaded value is its own last one
					assert.Equal(t, fmt.Sprintf("%d-%d", i, j-1), actual)
					a.SetAux(owner, value)
				} else {
					assert.Equal(t, value, actual)
				}
				assert.Equal(t, value, a.Aux(owner))
				if j%3 == 0 {
					// Removed, so the next iteration stores afresh
					a.SetAux(owner, nil)
					assert.Nil(t, a.Aux(owner))
				}
			}
		})
	}
	wg.Wait()
}

// TestAuxReadersSeeWholeEntries has readers run while one owner stores
// values and another owner flips between one and two owners, so a reader
// sees entries published both as a single owner and as several.
func TestAuxReadersSeeWholeEntries(t *testing.T) {
	var (
		a     aux
		wg    sync.WaitGroup
		stop  = make(chan struct{})
		fixed = new(int)
		other = new(int)
	)
	a.SetAux(fixed, "fixed")
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				assert.Equal(t, "fixed", a.Aux(fixed))
				if v := a.Aux(other); v != nil {
					assert.Equal(t, "other", v)
				}
			}
		})
	}
	for range 2000 {
		a.SetAux(other, "other")
		a.SetAux(other, nil)
	}
	close(stop)
	wg.Wait()
}

func TestAuxLoadOrStoreAllocs(t *testing.T) {
	owner, value := new(int), new(int)
	// Nodes are held for as long as a walk holds them, so count only what
	// attaching an owner allocates, not the node.
	const runs = 100
	nodes := make([]aux, runs+1) // AllocsPerRun makes one extra warm-up call
	next := 0
	allocs := testing.AllocsPerRun(runs, func() {
		nodes[next].LoadOrStoreAux(owner, value)
		next++
	})
	assert.Equal(t, float64(1), allocs, "one owner is one object")
}

var auxSink any

func BenchmarkAuxLoadOrStoreOneOwner(b *testing.B) {
	owner, value := new(int), new(int)
	b.ReportAllocs()
	for b.Loop() {
		var a aux
		auxSink, _ = a.LoadOrStoreAux(owner, value)
	}
}

func BenchmarkAuxLoadOrStoreNodes(b *testing.B) {
	// Nodes live on the heap for as long as the walk holds them, so keep
	// every one reachable to measure bytes per node held.
	owner, value := new(int), new(int)
	nodes := make([]aux, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	for i := range nodes {
		nodes[i].LoadOrStoreAux(owner, value)
	}
	auxSink = nodes
}

func BenchmarkAuxLookup(b *testing.B) {
	owner, value := new(int), new(int)
	var a aux
	a.LoadOrStoreAux(owner, value)
	b.ReportAllocs()
	for b.Loop() {
		auxSink = a.Aux(owner)
	}
}
