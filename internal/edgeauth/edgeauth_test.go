package edgeauth

import "testing"

func TestOrigin(t *testing.T) {
	for _, raw := range []string{"", "registry:5000", "https://", "https://user@registry", "https://registry/v2", "https://registry?q=1", "ftp://registry"} {
		if _, err := Origin(raw); err == nil {
			t.Errorf("accepted invalid origin %q", raw)
		}
	}
	u, err := Origin("https://registry.example.com:5000/")
	if err != nil || u.String() != "https://registry.example.com:5000" {
		t.Fatalf("origin: %v, %v", u, err)
	}
}
