package converter

import "unsafe"

// stringArena packs many short strings, like warnings and cleaned-up IPs, into shared 64 KB
// blocks, so millions of them take a few allocations instead of millions.
type stringArena struct {
	buf    []byte
	blocks [][]byte // reusable block pool when reset between streaming batches
	next   int
}

func (a *stringArena) reset() {
	a.next = 0
	if len(a.blocks) > 0 {
		a.buf = a.blocks[0][:0]
		a.next = 1
	} else {
		a.buf = a.buf[:0]
	}
}

func (a *stringArena) alloc(n int) []byte {
	if n > cap(a.buf)-len(a.buf) {
		if a.next < len(a.blocks) && cap(a.blocks[a.next]) >= n {
			a.buf = a.blocks[a.next][:0]
			a.next++
		} else {
			sz := max(64<<10, n)
			b := make([]byte, 0, sz)
			a.buf = b
			if len(a.blocks) < 16 {
				a.blocks = append(a.blocks, b)
				a.next = len(a.blocks)
			}
		}
	}
	off := len(a.buf)
	a.buf = a.buf[:off+n]
	return a.buf[off : off+n]
}

func (a *stringArena) clone(s string) string {
	if s == "" {
		return ""
	}
	b := a.alloc(len(s))
	copy(b, s)
	return unsafe.String(&b[0], len(b))
}

func (a *stringArena) concat2(s1, s2 string) string {
	b := a.alloc(len(s1) + len(s2))
	n := copy(b, s1)
	copy(b[n:], s2)
	return unsafe.String(&b[0], len(b))
}

func (a *stringArena) concat3(s1, s2, s3 string) string {
	b := a.alloc(len(s1) + len(s2) + len(s3))
	n := copy(b, s1)
	n += copy(b[n:], s2)
	copy(b[n:], s3)
	return unsafe.String(&b[0], len(b))
}

func (a *stringArena) quotedInto(prefix, q1, mid, q2, suffix string) string {
	if isSimpleASCII(q1) && isSimpleASCII(q2) {
		total := len(prefix) + 1 + len(q1) + 1 + len(mid) + 1 + len(q2) + 1 + len(suffix)
		b := a.alloc(total)
		n := copy(b, prefix)
		b[n] = '"'
		n++
		n += copy(b[n:], q1)
		b[n] = '"'
		n++
		n += copy(b[n:], mid)
		b[n] = '"'
		n++
		n += copy(b[n:], q2)
		b[n] = '"'
		n++
		copy(b[n:], suffix)
		return unsafe.String(&b[0], len(b))
	}
	return prefix + formatQuoted(q1) + mid + formatQuoted(q2) + suffix
}

func (a *stringArena) quotedSingle(prefix, q1, suffix string) string {
	if isSimpleASCII(q1) {
		total := len(prefix) + 1 + len(q1) + 1 + len(suffix)
		b := a.alloc(total)
		n := copy(b, prefix)
		b[n] = '"'
		n++
		n += copy(b[n:], q1)
		b[n] = '"'
		n++
		copy(b[n:], suffix)
		return unsafe.String(&b[0], len(b))
	}
	return prefix + formatQuoted(q1) + suffix
}

func isSimpleASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f || c == '\\' || c == '"' {
			return false
		}
	}
	return true
}
