package types

import "testing"

func TestFactIDFromRef(t *testing.T) {
	const id = "0b6f2c1e-4a8d-4f2b-9c3e-7d5a1b2c3d4e"
	for _, tc := range []struct{ in, want string }{
		{id, id},
		{"  " + id + "\n", id},
		{"https://shmem.example.com/f/" + id, id},
		{"https://shmem.example.com/f/" + id + "/", id},
		{"https://shmem.example.com/f/" + id + "?utm=x", id},
		{"<https://shmem.example.com/f/" + id + ">", id},
		{"<https://shmem.example.com/f/" + id + "|a title>", id},
		{"https://shmem.example.com/v1/facts/" + id, id},
		{"http://127.0.0.1:8706/#/fact/" + id, id},
		{"n-1234", "n-1234"},
		{"https://shmem.example.com/f/not-an-id", "https://shmem.example.com/f/not-an-id"},
		{"https://example.com/other/" + id, "https://example.com/other/" + id},
	} {
		if got := FactIDFromRef(tc.in); got != tc.want {
			t.Errorf("FactIDFromRef(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPermalink(t *testing.T) {
	if got := Permalink("https://shmem.example.com/", "abc"); got != "https://shmem.example.com/f/abc" {
		t.Errorf("Permalink = %q", got)
	}
	if got := Permalink("", "abc"); got != "" {
		t.Errorf("Permalink without a base = %q, want empty", got)
	}
}
