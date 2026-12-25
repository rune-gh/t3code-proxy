package quotahistory

import (
	"cmp"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"runtime/debug"
	"slices"

	"go.etcd.io/bbolt"
)

// latest returns, for each auth index in since, its newest successful record
// with since[index] <= t <= until: what a full scan would keep. It reads
// backwards and stops once every account is settled, normally after one round
// of polls. An account that only ever failed makes it read the whole range.
func (s *Store) latest(since map[string]int64, until int64) (found map[string]record, err error) {
	defer catchDamage(&err)()
	found = make(map[string]record, len(since))
	pending := maps.Clone(since)
	// Reading backwards passes the highest lower bound first.
	byBound := slices.SortedFunc(maps.Keys(since), func(a, b string) int { return cmp.Compare(since[b], since[a]) })
	err = s.db.View(func(tx *bbolt.Tx) error {
		c := tx.Bucket(samplesBucket).Cursor()
		k, v := c.Seek(timeKey(until + 1))
		if k == nil {
			k, v = c.Last()
		} else {
			k, v = c.Prev()
		}
		for ; len(k) >= 8; k, v = c.Prev() {
			t := int64(binary.BigEndian.Uint64(k[:8]))
			for len(byBound) > 0 && since[byBound[0]] > t {
				delete(pending, byBound[0])
				byBound = byBound[1:]
			}
			if len(pending) == 0 {
				return nil
			}
			if _, wanted := pending[string(k[8:])]; !wanted {
				continue
			}
			var rec record
			if errUnmarshal := json.Unmarshal(v, &rec); errUnmarshal != nil || rec.Error != "" {
				continue
			}
			found[rec.AuthIndex] = rec
			delete(pending, rec.AuthIndex)
		}
		return nil
	})
	return found, err
}

// catchDamage turns the panic or memory fault that reading a damaged page
// raises into an error. Start no longer reads the whole file, so old damage can
// first show while the hub is serving. Use it as: defer catchDamage(&err)()
func catchDamage(err *error) func() {
	previous := debug.SetPanicOnFault(true)
	return func() {
		debug.SetPanicOnFault(previous)
		if cause := recover(); cause != nil {
			*err = fmt.Errorf("quota-history: damaged database: %v", cause)
		}
	}
}
