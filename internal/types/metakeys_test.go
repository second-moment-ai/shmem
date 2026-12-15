package types

import (
	"errors"
	"strings"
	"testing"
)

func TestCheckClientMetaKeys(t *testing.T) {
	for _, ok := range []map[string]string{nil, {}, {"kind": "read", "branch": "dev", "shmem": "x", "my_shmem_key": "y"}} {
		if err := CheckClientMetaKeys(ok); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
	err := CheckClientMetaKeys(map[string]string{"kind": "read", "shmem_kind": "read", "shmem_x": "1"})
	if !errors.Is(err, ErrReservedMetaKey) || !strings.Contains(err.Error(), "shmem_kind, shmem_x") {
		t.Errorf("err = %v, want ErrReservedMetaKey naming both keys", err)
	}
}
