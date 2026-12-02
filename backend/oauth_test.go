package backend

import "testing"

// The configuration mistakes that must fail boot: a client metadata
// mapping that could not be used. The zero value is valid.
func TestOAuthConfigValidate(t *testing.T) {
	mapping := func(issuer, document string) map[string]string {
		return map[string]string{issuer: document}
	}
	cases := []struct {
		name    string
		cfg     OAuthConfig
		wantErr bool
	}{
		{name: "zero value keeps ordinary operation", cfg: OAuthConfig{}},
		{name: "metadata mapping", cfg: OAuthConfig{ClientMetadataURLs: mapping("https://as.example.com", "https://ava.example.com/client.json")}},
		{name: "metadata issuer over http", cfg: OAuthConfig{ClientMetadataURLs: mapping("http://as.example.com", "https://ava.example.com/client.json")}, wantErr: true},
		{name: "metadata document over http", cfg: OAuthConfig{ClientMetadataURLs: mapping("https://as.example.com", "http://ava.example.com/client.json")}, wantErr: true},
		{name: "metadata issuer with a query", cfg: OAuthConfig{ClientMetadataURLs: mapping("https://as.example.com?x=1", "https://ava.example.com/client.json")}, wantErr: true},
		{name: "metadata issuer with an empty query", cfg: OAuthConfig{ClientMetadataURLs: mapping("https://as.example.com?", "https://ava.example.com/client.json")}, wantErr: true},
		{name: "metadata issuer with a fragment", cfg: OAuthConfig{ClientMetadataURLs: mapping("https://as.example.com#frag", "https://ava.example.com/client.json")}, wantErr: true},
		{name: "metadata document with a fragment", cfg: OAuthConfig{ClientMetadataURLs: mapping("https://as.example.com", "https://ava.example.com/client.json#frag")}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if tc.wantErr && err == nil {
				t.Fatal("invalid configuration accepted")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("valid configuration rejected: %v", err)
			}
		})
	}
}
