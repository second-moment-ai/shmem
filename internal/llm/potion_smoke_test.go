package llm

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestPotionEmbedderSmoke(t *testing.T) {
	if os.Getenv("POTION_SMOKE") == "" {
		t.Skip("set POTION_SMOKE=1 (downloads a model on first run)")
	}
	e, err := NewPotionEmbedder("")
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if err := e.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	v, err := e.Embed([]string{"What kind of coffee do I prefer in the morning?"})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("first call (incl model load): %v, dims=%d, id=%s", time.Since(start), len(v[0]), e.ModelID())

	start = time.Now()
	const n = 200
	for i := 0; i < n; i++ {
		if _, err := e.Embed([]string{"which laptop did I buy first"}); err != nil {
			t.Fatal(err)
		}
	}
	per := float64(time.Since(start).Microseconds()) / n / 1000
	t.Logf("%d query embeds: %v (%.3fms each)", n, time.Since(start), per)
}
