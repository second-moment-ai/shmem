package accountdb

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/storeloc"
)

func BenchmarkReadState(b *testing.B) {
	for _, scope := range []Scope{Account, Groups} {
		name := map[Scope]string{Account: "account", Groups: "groups"}[scope]
		b.Run(name, func(b *testing.B) {
			loc := storeloc.Location{Root: b.TempDir()}
			if err := WriteState(loc, scope, "a.json", []byte("{}")); err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, _, err := ReadState(loc, scope, "a.json"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
