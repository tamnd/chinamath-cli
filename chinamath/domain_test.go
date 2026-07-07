package chinamath

import (
	"testing"
)

func TestDomainScheme(t *testing.T) {
	info := Domain{}.Info()
	if info.Scheme != "chinamath" {
		t.Errorf("Scheme = %q, want chinamath", info.Scheme)
	}
}
