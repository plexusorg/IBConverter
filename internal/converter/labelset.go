package converter

import (
	"hash/maphash"
	"strconv"
)

// labelSet tracks which Plex labels are taken. Up to 4,096 labels it uses a map. Past that it
// switches to 16 hash tables of 80-bit fingerprints, 10 bytes a label with no pointers for the
// garbage collector to scan, that grow by 1.5x at a time.
type labelSet struct {
	s1, s2  maphash.Seed
	small   map[string]struct{}
	sharded bool
	shards  [labelSetShards]fpShard
}

const (
	labelSetSmallLimit = 4096
	labelSetShards     = 16
	labelSetShardShift = 60 // top 4 bits of h1 pick shard (0..15)
)

type fpShard struct {
	h1    []uint64 // 0 means empty slot
	h2    []uint16
	count int
}

func newLabelSet() *labelSet {
	return &labelSet{
		s1:    maphash.MakeSeed(),
		s2:    maphash.MakeSeed(),
		small: make(map[string]struct{}, 64),
	}
}

func (ls *labelSet) hash(s string) (uint64, uint16) {
	h1 := maphash.String(ls.s1, s)
	if h1 == 0 {
		h1 = 1
	}
	h2 := uint16(maphash.String(ls.s2, s))
	return h1, h2
}

// claimWithHash claims base (using precomputed hashes h1, h2) or the first free base-2, base-3, ...
func (ls *labelSet) claimWithHash(base string, h1 uint64, h2 uint16) string {
	if !ls.sharded {
		if _, exists := ls.small[base]; !exists {
			ls.small[base] = struct{}{}
			if len(ls.small) > labelSetSmallLimit {
				ls.migrateToShards()
			}
			return base
		}
		for i := 2; ; i++ {
			suffix := "-" + strconv.Itoa(i)
			label := truncateRunes(base, MaxPlexLabelLength-len(suffix)) + suffix
			if _, exists := ls.small[label]; !exists {
				ls.small[label] = struct{}{}
				if len(ls.small) > labelSetSmallLimit {
					ls.migrateToShards()
				}
				return label
			}
		}
	}

	if ls.insertFP(h1, h2) {
		return base
	}
	for i := 2; ; i++ {
		suffix := "-" + strconv.Itoa(i)
		label := truncateRunes(base, MaxPlexLabelLength-len(suffix)) + suffix
		lh1, lh2 := ls.hash(label)
		if ls.insertFP(lh1, lh2) {
			return label
		}
	}
}

func (ls *labelSet) migrateToShards() {
	ls.sharded = true
	for s := range ls.small {
		h1, h2 := ls.hash(s)
		ls.insertFP(h1, h2)
	}
	ls.small = nil
}

func (ls *labelSet) insertFP(h1 uint64, h2 uint16) bool {
	sh := &ls.shards[h1>>labelSetShardShift]
	return sh.insert(h1, h2)
}

func (s *fpShard) insert(h1 uint64, h2 uint16) bool {
	// Grow by about 1.5x once a table is 75% full.
	if s.count*4 >= len(s.h1)*3 {
		s.grow()
	}
	n := len(s.h1)
	idx := fastrange(h1, n)
	for {
		cur := s.h1[idx]
		if cur == 0 {
			s.h1[idx] = h1
			s.h2[idx] = h2
			s.count++
			return true
		}
		if cur == h1 && s.h2[idx] == h2 {
			return false
		}
		idx++
		if idx == n {
			idx = 0
		}
	}
}

func (s *fpShard) grow() {
	oldH1 := s.h1
	oldH2 := s.h2
	newCap := 512
	if len(oldH1) > 0 {
		newCap = len(oldH1) + len(oldH1)/2
		// Round up to multiple of 64.
		newCap = (newCap + 63) &^ 63
	}
	newH1 := make([]uint64, newCap)
	newH2 := make([]uint16, newCap)
	for i, k1 := range oldH1 {
		if k1 == 0 {
			continue
		}
		k2 := oldH2[i]
		idx := fastrange(k1, newCap)
		for newH1[idx] != 0 {
			idx++
			if idx == newCap {
				idx = 0
			}
		}
		newH1[idx] = k1
		newH2[idx] = k2
	}
	s.h1 = newH1
	s.h2 = newH2
}

// fastrange maps a 64-bit hash to [0, n) using Lemire's multiply-shift without integer division.
// Uses bits [28..60) of h1 (distinct from the top 4 shard-selection bits [60..64)).
func fastrange(h1 uint64, n int) int {
	return int((uint64(uint32(h1>>28)) * uint64(n)) >> 32)
}
