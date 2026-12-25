package quotahistory

import (
	"cmp"
	"encoding/binary"
	"encoding/json"
	"maps"
	"slices"

	"go.etcd.io/bbolt"
)

// latestSamples is the result of Store.latest.
type latestSamples struct {
	// records holds each account's newest successful record.
	records map[string]record
	// noSuccessAfter holds, per account, a time after which the store has no
	// successful sample. Empty when the store has samples newer than the search.
	noSuccessAfter map[string]int64
	// read counts the samples that had to be decoded or stepped over.
	read int
}

// latest finds, for each auth index in since, the newest successful record with
// since[index] <= t <= until. The result is what a full scan would keep. It
// reads backwards, so it normally ends after one round of polls. An account
// that keeps failing is followed through its NoSuccessAfter, because every
// sample stepped over can cost a disk read.
func (s *Store) latest(since map[string]int64, until int64) (latestSamples, error) {
	out := latestSamples{records: make(map[string]record, len(since)), noSuccessAfter: make(map[string]int64, len(since))}
	pending := maps.Clone(since)
	// Reading backwards passes the highest lower bound first.
	byBound := slices.SortedFunc(maps.Keys(since), func(a, b string) int { return cmp.Compare(since[b], since[a]) })
	keep := func(index string, rec record) {
		out.records[index] = rec
		delete(pending, index)
	}
	errView := s.db.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(samplesBucket)
		rewoundAt := int64(bucket.Sequence())
		c := bucket.Cursor()
		k, v := c.Seek(timeKey(until + 1))
		newerExist := k != nil
		if newerExist {
			k, v = c.Prev()
		} else {
			k, v = c.Last()
		}
		for ; len(k) >= 8; k, v = c.Prev() {
			t := int64(binary.BigEndian.Uint64(k[:8]))
			for len(byBound) > 0 && since[byBound[0]] > t {
				delete(pending, byBound[0])
				byBound = byBound[1:]
			}
			if len(pending) == 0 {
				break
			}
			out.read++
			if _, wanted := pending[string(k[8:])]; !wanted {
				continue
			}
			index := string(k[8:])
			var rec record
			if errUnmarshal := json.Unmarshal(v, &rec); errUnmarshal != nil {
				continue
			}
			if rec.Error == "" {
				keep(index, rec)
				continue
			}
			if rec.NoSuccessAfter == 0 || t <= rewoundAt {
				continue
			}
			if rec.NoSuccessAfter < since[index] {
				delete(pending, index)
				continue
			}
			var earlier record
			value := bucket.Get(sampleKey(rec.NoSuccessAfter, index))
			if value != nil && json.Unmarshal(value, &earlier) == nil && earlier.Error == "" {
				keep(index, earlier)
			}
		}
		if newerExist {
			return nil
		}
		for index, oldest := range since {
			out.noSuccessAfter[index] = oldest - 1
			if rec, found := out.records[index]; found {
				out.noSuccessAfter[index] = rec.T
			}
		}
		return nil
	})
	return out, errView
}

// markRewound makes latest ignore the NoSuccessAfter of every sample up to t.
// The bucket's sequence number is otherwise unused.
func (s *Store) markRewound(t int64) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(samplesBucket).SetSequence(uint64(t))
	})
}

// putSample stores one poll result. A failed one also records how far back
// latest need not look for that account.
func (r *Recorder) putSample(store *Store, rec record) error {
	if newest := store.lastTime(); rec.T < newest {
		// The clock was set back. This sample lands behind failures that say
		// nothing is there, so what is known up to the newest one is void.
		clear(r.noSuccessAfter)
		if errMark := store.markRewound(newest); errMark != nil {
			return errMark
		}
		return store.put(rec)
	}
	if rec.Error != "" {
		if after := r.noSuccessAfter[rec.AuthIndex]; after > 0 && after < rec.T {
			rec.NoSuccessAfter = after
		}
		return store.put(rec)
	}
	if errPut := store.put(rec); errPut != nil {
		return errPut
	}
	r.noSuccessAfter[rec.AuthIndex] = rec.T
	return nil
}
