package db

import (
	"path/filepath"
	"sync"
	"testing"
)

// SQLite answers SQLITE_BUSY at once, without its busy handler, while another
// connection switches a new file to WAL.
func TestNewDatabaseOpenedByManyAtOnce(t *testing.T) {
	const openers = 8
	for round := range 60 {
		path := filepath.Join(t.TempDir(), "new.db")
		start := make(chan struct{})
		errs := make([]error, openers)
		var wg sync.WaitGroup
		for i := range openers {
			wg.Go(func() {
				<-start
				store, err := OpenAlreadyMigrated(path)
				if err != nil {
					errs[i] = err
					return
				}
				errs[i] = store.Close()
			})
		}
		close(start)
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
		}
	}
}
