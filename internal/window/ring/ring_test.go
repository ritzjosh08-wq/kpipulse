package ring

import (
	"reflect"
	"testing"
)

func TestBuffer(t *testing.T) {
	tests := []struct {
		name    string
		cap     int
		push    []int
		want    []int
		evicted int
	}{
		{"empty", 3, nil, nil, 0},
		{"partial", 3, []int{1, 2}, []int{1, 2}, 0},
		{"full", 3, []int{1, 2, 3}, []int{1, 2, 3}, 0},
		{"wrap", 3, []int{1, 2, 3, 4, 5}, []int{3, 4, 5}, 2},
		{"wrap twice", 2, []int{1, 2, 3, 4, 5, 6, 7}, []int{6, 7}, 5},
		{"cap clamp", 0, []int{1, 2}, []int{2}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := New[int](tt.cap)
			evicted := 0
			for _, v := range tt.push {
				if _, ev := b.Push(v); ev {
					evicted++
				}
			}
			if got := b.AppendTo(nil); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("AppendTo = %v, want %v", got, tt.want)
			}
			if evicted != tt.evicted || b.Len() != len(tt.want) {
				t.Fatalf("evicted=%d len=%d", evicted, b.Len())
			}
			var viaDo []int
			b.Do(func(v int) { viaDo = append(viaDo, v) })
			if !reflect.DeepEqual(viaDo, tt.want) {
				t.Fatalf("Do = %v", viaDo)
			}
			for i, w := range tt.want {
				if b.At(i) != w {
					t.Fatalf("At(%d) = %d", i, b.At(i))
				}
			}
			last, ok := b.Last()
			if ok != (len(tt.want) > 0) || (ok && last != tt.want[len(tt.want)-1]) {
				t.Fatalf("Last = %d, %v", last, ok)
			}
		})
	}
}

func TestEvictedValueAndReset(t *testing.T) {
	b := New[string](2)
	b.Push("a")
	b.Push("b")
	old, ev := b.Push("c")
	if !ev || old != "a" || !b.Full() || b.Cap() != 2 {
		t.Fatalf("old=%q ev=%v", old, ev)
	}
	b.Reset()
	if b.Len() != 0 || b.Full() {
		t.Fatal("reset")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("At out of range did not panic")
		}
	}()
	b.At(0)
}

func BenchmarkPush(b *testing.B) {
	r := New[float64](1024)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		r.Push(float64(i))
	}
}
