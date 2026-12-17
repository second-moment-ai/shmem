package accountdb

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/storeloc"
)

func BenchmarkReadState(b *testing.B) {
	loc := storeloc.Location{Root: b.TempDir()}
	if err := WriteState(loc, "a.json", []byte("{}")); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := ReadState(loc, "a.json"); err != nil {
			b.Fatal(err)
		}
	}
}
