package security

import "testing"

func TestValidateHTTPURL(t *testing.T) {
	tests := []struct {
		name         string
		raw          string
		allowPrivate bool
		wantErr      bool
	}{
		{"public https", "https://api.openai.com/v1", false, false},
		{"file scheme rejected", "file:///etc/passwd", true, true},
		{"ftp scheme rejected", "ftp://example.com/a", true, true},
		{"metadata v4 always blocked", "http://169.254.169.254/latest/meta-data", true, true},
		{"unspecified v4 always blocked", "http://0.0.0.0:8080", true, true},
		{"link-local v6 always blocked", "http://[fe80::1]/", true, true},
		{"loopback blocked when allowPrivate=false", "http://127.0.0.1:11434", false, true},
		{"localhost blocked when allowPrivate=false", "http://localhost:11434", false, true},
		{"rfc1918 blocked when allowPrivate=false", "http://192.168.1.50:8082", false, true},
		{"loopback allowed when allowPrivate=true", "http://127.0.0.1:11434", true, false},
		{"rfc1918 allowed when allowPrivate=true", "http://192.168.1.50:8082", true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateHTTPURL(tc.raw, tc.allowPrivate)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateHTTPURL(%q, %v) err=%v, wantErr=%v", tc.raw, tc.allowPrivate, err, tc.wantErr)
			}
		})
	}
}
