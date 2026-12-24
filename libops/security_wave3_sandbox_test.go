package libops

import "testing"

func TestSecurityWave3Sandbox_M15_IsWithinRoot(t *testing.T) {
	cases := []struct {
		name   string
		root   string
		target string
		want   bool
	}{
		{"sameRoot", "/tmp/ws", "/tmp/ws", true},
		{"nestedChild", "/tmp/ws", "/tmp/ws/sub/file.txt", true},
		{"uncleanInside", "/tmp/ws/", "/tmp/ws/sub/../file.txt", true},
		{"uncleanRoot", "/tmp/ws/../ws", "/tmp/ws/file.txt", true},
		{"uncleanTraversalOutside", "/tmp/ws", "/tmp/ws/../outside", false},
		{"parentViaDotDot", "/tmp/ws", "/tmp/ws/..", false},
		{"deepTraversalOutside", "/tmp/ws", "/tmp/ws/sub/../../outside", false},
		{"siblingPrefixCollision", "/tmp/ws", "/tmp/ws2", false},
		{"siblingNested", "/tmp/ws", "/tmp/ws2/file.txt", false},
		{"filesystemRoot", "/", "/etc/passwd", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isWithinRoot(tc.root, tc.target); got != tc.want {
				t.Fatalf("isWithinRoot(%q, %q) = %v, want %v", tc.root, tc.target, got, tc.want)
			}
		})
	}
}

func TestSecurityWave3Sandbox_M16_SecretNameNormalization(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		// Exact and trailing dot/space variants
		{".env", true},
		{".env ", true},
		{".env.", true},
		{".env...", true},
		{".ENV .", true},
		{".env.local", true},
		{".env.local ", true},
		{".env.production.", true},
		{"credentials", true},
		{"credentials.", true},
		{"credentials.json", true},
		{"credentials.json.", true},
		{"credentials.json ", true},
		{".credentials.json .", true},
		{"id_rsa", true},
		{"id_rsa...", true},
		{"id_ed25519 ", true},
		{"server.pem.", true},
		{"private.key ", true},
		{"cert.crt. ", true},
		{"CERT.DER ", true},
		{"cert.p12.", true},

		// NTFS alternate data streams
		{".env::$DATA", true},
		{".env:stream", true},
		{".ENV::$DATA", true},
		{".env .::$DATA", true},
		{"credentials.json:foo", true},
		{"credentials.json::$DATA", true},
		{"credentials.json. :$DATA", true},
		{"server.pem::$DATA", true},
		{"id_rsa:stream", true},
		{".env.local:stream", true},
		{".env.example:hidden", true},
		{"foo:bar.pem", true},

		// Safe templates and normal files (leading dots preserved)
		{".env.example", false},
		{".env.sample", false},
		{".env.template", false},
		{".env.dist", false},
		{".env.schema", false},
		{".env.example ", false},
		{".env.template.", false},
		{".npmrc", false},
		{".gitignore", false},
		{".eslintrc.json", false},
		{"config.json", false},
		{"README.md", false},
		{"notes:readme.txt", false},
		{"...", false},
		{"   ", false},
	}

	for _, tc := range cases {
		t.Run("name/"+tc.name, func(t *testing.T) {
			if got := isBlockedSecretName(tc.name); got != tc.want {
				t.Fatalf("isBlockedSecretName(%q) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}

	relCases := []struct {
		rel  string
		want bool
	}{
		{".ssh/id_rsa", true},
		{".aws/credentials", true},
		{".git/config", true},
		{".git /config", true},
		{".ssh./config", true},
		{".aws::$DATA/config", true},
		{"sub/.env ", true},
		{"sub/credentials.json::$DATA", true},
		{"src/main.go", false},
		{".env.example", false},
		{".github/workflows/ci.yml", false},
	}

	for _, tc := range relCases {
		t.Run("rel/"+tc.rel, func(t *testing.T) {
			if got := isBlockedSecretRelPath(tc.rel); got != tc.want {
				t.Fatalf("isBlockedSecretRelPath(%q) = %v, want %v", tc.rel, got, tc.want)
			}
		})
	}
}
