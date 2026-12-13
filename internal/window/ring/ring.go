// Package ring provides a generic fixed-capacity ring buffer.
package ring

// Buffer holds the most recent Cap() values pushed into it. Push is O(1)
// and never allocates after New. The zero value is not usable; call New.
// A Buffer is not safe for concurrent use.
type Buffer[T any] struct {
	buf  []T
	head int // index of the oldest element
	n    int
}

// New returns an empty buffer with the given capacity (at least 1).
func New[T any](capacity int) *Buffer[T] {
	if capacity < 1 {
		capacity = 1
	}
	return &Buffer[T]{buf: make([]T, capacity)}
}

// Cap returns the capacity.
func (b *Buffer[T]) Cap() int { return len(b.buf) }

// Len returns the number of stored values.
func (b *Buffer[T]) Len() int { return b.n }

// Full reports whether Len() == Cap().
func (b *Buffer[T]) Full() bool { return b.n == len(b.buf) }

// Push appends v. When the buffer is full the oldest value is overwritten
// and returned with evicted = true.
func (b *Buffer[T]) Push(v T) (old T, evicted bool) {
	if b.n < len(b.buf) {
		b.buf[(b.head+b.n)%len(b.buf)] = v
		b.n++
		return old, false
	}
	old = b.buf[b.head]
	b.buf[b.head] = v
	b.head = (b.head + 1) % len(b.buf)
	return old, true
}

// At returns the i-th value, oldest first (0 <= i < Len()). It panics on
// an out-of-range index, like a slice.
func (b *Buffer[T]) At(i int) T {
	if i < 0 || i >= b.n {
		panic("ring: index out of range")
	}
	return b.buf[(b.head+i)%len(b.buf)]
}

// Last returns the newest value and false when empty.
func (b *Buffer[T]) Last() (T, bool) {
	var zero T
	if b.n == 0 {
		return zero, false
	}
	return b.At(b.n - 1), true
}

// Do calls fn for every value, oldest first.
func (b *Buffer[T]) Do(fn func(T)) {
	for i := 0; i < b.n; i++ {
		fn(b.buf[(b.head+i)%len(b.buf)])
	}
}

// AppendTo appends the values, oldest first, to dst and returns it.
func (b *Buffer[T]) AppendTo(dst []T) []T {
	first := b.buf[b.head:min(b.head+b.n, len(b.buf))]
	dst = append(dst, first...)
	if rest := b.n - len(first); rest > 0 {
		dst = append(dst, b.buf[:rest]...)
	}
	return dst
}

// Reset empties the buffer without freeing memory.
func (b *Buffer[T]) Reset() {
	var zero T
	for i := range b.buf {
		b.buf[i] = zero
	}
	b.head, b.n = 0, 0
}
