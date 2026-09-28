package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// sink prevents compiler from eliding benchmark calls.
var sink any

var benchTopics = []string{
	"machine learning", "cooking recipes", "travel adventures",
	"software engineering", "quantum physics", "music theory",
	"basketball games", "gardening tips", "history books", "photography",
}

func benchFacts(n int) []types.Fact {
	facts := make([]types.Fact, n)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range facts {
		facts[i] = types.Fact{
			ID:        types.NewFactID(),
			Content:   fmt.Sprintf("[user] Discussion about %s: fact number %d with details about %s and related concepts for testing purposes", benchTopics[i%len(benchTopics)], i, benchTopics[(i+3)%len(benchTopics)]),
			Source:    types.SourceUser,
			Timestamp: base.Add(time.Duration(i) * time.Minute),
			Metadata: map[string]string{
				"session_id": fmt.Sprintf("session_%d", i/10),
				"turn_idx":   fmt.Sprintf("%d", i%10),
			},
		}
	}
	return facts
}

func openWithPragmas(b *testing.B, pragmas ...string) *FactStore {
	b.Helper()
	s, err := Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	for _, p := range pragmas {
		if _, err := s.db.Exec(p); err != nil {
			b.Fatalf("pragma %q: %v", p, err)
		}
	}
	return s
}

func populateStore(b *testing.B, s *FactStore, facts []types.Fact) {
	b.Helper()
	// Use a transaction for fast bulk insert during setup
	tx, err := s.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO facts (id, content, source, timestamp, metadata) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		b.Fatal(err)
	}
	for _, f := range facts {
		_, err := stmt.Exec(string(f.ID), f.Content, string(f.Source), f.Timestamp.Format(time.RFC3339Nano), `{"session_id":"s","turn_idx":"0"}`)
		if err != nil {
			b.Fatal(err)
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
}

// --- Insert benchmarks ---

func BenchmarkInsertSingle(b *testing.B) {
	facts := benchFacts(b.N)
	s := openWithPragmas(b)
	defer s.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.Add(facts[i]); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "facts/sec")
}

func BenchmarkInsertBatch(b *testing.B) {
	// Benchmark inserting 1000 facts in a single explicit transaction.
	// Demonstrates the optimization opportunity vs individual Add() calls.
	const batchSize = 1000
	facts := benchFacts(batchSize * (b.N + 1))
	s := openWithPragmas(b)
	defer s.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		batch := facts[i*batchSize : (i+1)*batchSize]
		tx, err := s.db.Begin()
		if err != nil {
			b.Fatal(err)
		}
		stmt, err := tx.Prepare(`INSERT INTO facts (id, content, source, timestamp, metadata) VALUES (?, ?, ?, ?, ?)`)
		if err != nil {
			b.Fatal(err)
		}
		for _, f := range batch {
			_, err := stmt.Exec(string(f.ID), f.Content, string(f.Source), f.Timestamp.Format(time.RFC3339Nano), `{"session_id":"s","turn_idx":"0"}`)
			if err != nil {
				b.Fatal(err)
			}
		}
		stmt.Close()
		if err := tx.Commit(); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(b.N*batchSize)/b.Elapsed().Seconds(), "facts/sec")
}

// --- Read benchmarks ---

func BenchmarkLen(b *testing.B) {
	for _, n := range []int{500, 1000, 5000} {
		b.Run(fmt.Sprintf("%d", n), func(b *testing.B) {
			s := openWithPragmas(b)
			defer s.Close()
			populateStore(b, s, benchFacts(n))

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				sink, _ = s.Len()
			}
		})
	}
}

func BenchmarkAll(b *testing.B) {
	for _, n := range []int{500, 1000, 5000} {
		b.Run(fmt.Sprintf("%d", n), func(b *testing.B) {
			s := openWithPragmas(b)
			defer s.Close()
			populateStore(b, s, benchFacts(n))

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				sink, _ = s.All()
			}
		})
	}
}

func BenchmarkGet(b *testing.B) {
	facts := benchFacts(1000)
	s := openWithPragmas(b)
	defer s.Close()
	populateStore(b, s, facts)
	id := facts[500].ID

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sink, _ = s.Get(id)
	}
}

func BenchmarkGetMany(b *testing.B) {
	facts := benchFacts(1000)
	for _, n := range []int{10, 50, 200} {
		b.Run(fmt.Sprintf("%d", n), func(b *testing.B) {
			s := openWithPragmas(b)
			defer s.Close()
			populateStore(b, s, facts)

			ids := make([]types.FactID, n)
			for i := range ids {
				ids[i] = facts[i*len(facts)/n].ID
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				sink, _ = s.GetMany(ids)
			}
		})
	}
}

// --- Pragma comparison benchmarks ---

func BenchmarkInsertWithPragmas(b *testing.B) {
	configs := []struct {
		name    string
		pragmas []string
	}{
		{"default", nil},
		{"sync_normal", []string{"PRAGMA synchronous=NORMAL"}},
		{"all_tuned", []string{
			"PRAGMA synchronous=NORMAL",
			"PRAGMA cache_size=10000",
			"PRAGMA mmap_size=268435456",
		}},
	}
	for _, cfg := range configs {
		b.Run(cfg.name, func(b *testing.B) {
			facts := benchFacts(b.N)
			s := openWithPragmas(b, cfg.pragmas...)
			defer s.Close()

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := s.Add(facts[i]); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "facts/sec")
		})
	}
}

func BenchmarkAllWithPragmas(b *testing.B) {
	configs := []struct {
		name    string
		pragmas []string
	}{
		{"default", nil},
		{"sync_normal", []string{"PRAGMA synchronous=NORMAL"}},
		{"cache_10k", []string{"PRAGMA cache_size=10000"}},
		{"mmap_256m", []string{"PRAGMA mmap_size=268435456"}},
		{"all_tuned", []string{
			"PRAGMA synchronous=NORMAL",
			"PRAGMA cache_size=10000",
			"PRAGMA mmap_size=268435456",
		}},
	}
	facts := benchFacts(5000)

	for _, cfg := range configs {
		b.Run(cfg.name, func(b *testing.B) {
			s := openWithPragmas(b, cfg.pragmas...)
			defer s.Close()
			populateStore(b, s, facts)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				sink, _ = s.All()
			}
		})
	}
}
