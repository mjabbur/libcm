package libops

import (
	"strings"
	"testing"
)

func TestSecurityReauditRipwire_FilterXMLAndFileURLs(t *testing.T) {
	ws := t.TempDir()
	writeAuditFile(t, ws, "src/app.go", "package app\nfunc RunApp() int {\n\treturn 1\n}\n", 0o644)

	var payload string
	runner := &wave3RipwireMock{fn: func(_ string, _ []string) (string, string, error) {
		return payload, "", nil
	}}
	v, _ := bindAuditRuntime(t, Config{WorkspaceRoot: ws, RipwireRunner: runner})

	t.Run("xml_nested_chardata_and_cdata", func(t *testing.T) {
		payload = strings.Join([]string{
			`<rw>`,
			`  <error>failed reading .env:1</error>`,
			`  <nested><output>safe line` + "\n" + `.env:1:SECRET=1` + "\n" + `file:///repo/credentials/db.json:1:CRED_SECRET` + "\n" + `src/app.go:2:RunApp</output></nested>`,
			`  <raw><![CDATA[failed reading .env:1` + "\n" + `src/app.go:3:helper]]></raw>`,
			`  <split>.<![CDATA[env]]>:1</split>`,
			`  <msg>func helper(credentials string) {}</msg>`,
			`</rw>`,
		}, "\n")

		out := evalAudit(t, v, `lib.rw.grep("anything")`).(map[string]any)["output"].(string)
		for _, leaked := range []string{".env:1", "SECRET=1", "credentials/db.json", "CRED_SECRET"} {
			if strings.Contains(out, leaked) {
				t.Fatalf("XML CharData/CDATA leaked %q in %q", leaked, out)
			}
		}
		for _, want := range []string{"safe line", "src/app.go:2:RunApp", "src/app.go:3:helper", "func helper(credentials string) {}"} {
			if !strings.Contains(out, want) {
				t.Fatalf("XML CharData/CDATA dropped safe content %q in %q", want, out)
			}
		}
	})

	t.Run("xml_all_attributes_inspected", func(t *testing.T) {
		payload = strings.Join([]string{
			`<rw>`,
			`  <node src="credentials/db.json"/>`,
			`  <node custom="credentials/db.json"/>`,
			`  <node detail="failed reading .env:1"/>`,
			`  <node location="file:///repo/.env:1:secret"/>`,
			`  <node ref="uri=file://localhost/repo/.ssh/id_rsa"/>`,
			`  <node safe="src/app.go" text="func helper(credentials string) {}" href="https://example.com/.env"/>`,
			`</rw>`,
		}, "\n")

		out := evalAudit(t, v, `lib.rw.grep("anything")`).(map[string]any)["output"].(string)
		for _, leaked := range []string{"credentials/db.json", ".env:1", "id_rsa", "detail=", "location=", ` ref="`, "custom="} {
			if strings.Contains(out, leaked) {
				t.Fatalf("XML attributes leaked %q in %q", leaked, out)
			}
		}
		for _, want := range []string{`safe="src/app.go"`, `func helper(credentials string) {}`, `https://example.com/.env`} {
			if !strings.Contains(out, want) {
				t.Fatalf("XML attributes dropped safe content %q in %q", want, out)
			}
		}
	})

	t.Run("plaintext_file_urls_filtered_web_urls_preserved", func(t *testing.T) {
		payload = strings.Join([]string{
			`file:///repo/.env:1:secret`,
			`file://localhost/repo/.env:1:secret`,
			`error reading file:///repo/credentials/db.json:1:CRED_SECRET`,
			`uri=file:///repo/.ssh/id_rsa:1:PRIVATE_KEY`,
			`uri:file:///repo/.env:1:secret`,
			`file:///repo/%2eenv:1:secret`,
			`file:///repo/src/app.go:2:func RunApp() int {`,
			`file:///repo/.env.example:1:PUBLIC=ok`,
			`https://example.com/.env:1:docs`,
			`http://localhost:8080/credentials`,
			`src/app.go:3:func helper(credentials string) {}`,
		}, "\n")

		out := evalAudit(t, v, `lib.rw.grep("anything")`).(map[string]any)["output"].(string)
		for _, leaked := range []string{
			"file:///repo/.env:1",
			"file://localhost/repo/.env",
			"CRED_SECRET",
			"PRIVATE_KEY",
			"id_rsa",
			"uri:file:///repo/.env",
			"%2eenv",
		} {
			if strings.Contains(out, leaked) {
				t.Fatalf("plain-text leaked %q in %q", leaked, out)
			}
		}
		for _, want := range []string{
			`file:///repo/src/app.go:2:func RunApp() int {`,
			`file:///repo/.env.example:1:PUBLIC=ok`,
			`https://example.com/.env:1:docs`,
			`http://localhost:8080/credentials`,
			`src/app.go:3:func helper(credentials string) {}`,
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("plain-text dropped safe line %q in %q", want, out)
			}
		}
	})

	t.Run("plaintext_non_web_url_schemes_filtered", func(t *testing.T) {
		payload = strings.Join([]string{
			`error reading ftp://host/repo/.env:1:secret`,
			`fetch s3://bucket/credentials/db.json`,
			`remote ssh://host/.ssh/id_rsa`,
			`uri:s3://bucket/.env?version=1#frag`,
			`error reading ftp://host/repo/%2eenv:1:secret`,
			`safe ftp://host/repo/src/app.go:2:RunApp`,
			`https://example.com/.env:1:docs`,
			`http://localhost:8080/credentials`,
		}, "\n")

		out := evalAudit(t, v, `lib.rw.grep("anything")`).(map[string]any)["output"].(string)
		for _, leaked := range []string{
			"ftp://host/repo/.env",
			"s3://bucket/credentials/db.json",
			"ssh://host/.ssh/id_rsa",
			"s3://bucket/.env",
			"%2eenv",
		} {
			if strings.Contains(out, leaked) {
				t.Fatalf("non-web URL leaked %q in %q", leaked, out)
			}
		}
		for _, want := range []string{
			`safe ftp://host/repo/src/app.go:2:RunApp`,
			`https://example.com/.env:1:docs`,
			`http://localhost:8080/credentials`,
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("non-web URL test dropped safe line %q in %q", want, out)
			}
		}
	})

	t.Run("xml_procinst_directive_comment_filtered", func(t *testing.T) {
		cases := []struct {
			name    string
			in      string
			leaked  []string
			want    []string
		}{
			{
				name:   "procinst_blocked_xml_decl_preserved",
				in:     `<?xml version="1.0"?><rw><?x .env:1:CRED_SECRET ?><hit file="a.go"/></rw>`,
				leaked: []string{".env:1:CRED_SECRET", "<?x ", "CRED_SECRET"},
				want:   []string{`<?xml version="1.0"?>`, `file="a.go"`},
			},
			{
				name:   "directive_blocked",
				in:     `<!DOCTYPE x SYSTEM ".env"><rw><hit file="a.go"/></rw>`,
				leaked: []string{"DOCTYPE", ".env"},
				want:   []string{`file="a.go"`},
			},
			{
				name:   "comment_blocked",
				in:     `<rw><!-- .env:1:SECRET --><hit file="a.go"/></rw>`,
				leaked: []string{"SECRET", ".env", "<!--"},
				want:   []string{`file="a.go"`},
			},
			{
				name:   "harmless_xml_decl_only",
				in:     `<?xml version="1.0"?><rw><hit file="a.go"/></rw>`,
				leaked: nil,
				want:   []string{`<?xml version="1.0"?>`, `<hit file="a.go"/>`},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// Exercise filterRipwireXML directly so XML Comment handling is verified even before stripRipwireLegend.
				out, ok := filterRipwireXML(tc.in, ".")
				if !ok {
					t.Fatalf("filterRipwireXML returned ok=false for %q", tc.in)
				}
				for _, l := range tc.leaked {
					if strings.Contains(out, l) {
						t.Fatalf("filterRipwireXML leaked %q in %q", l, out)
					}
				}
				for _, w := range tc.want {
					if !strings.Contains(out, w) {
						t.Fatalf("filterRipwireXML missing %q in %q", w, out)
					}
				}

				// Also exercise end-to-end via lib.rw.grep.
				payload = tc.in
				e2e := evalAudit(t, v, `lib.rw.grep("anything")`).(map[string]any)["output"].(string)
				for _, l := range tc.leaked {
					if strings.Contains(e2e, l) {
						t.Fatalf("lib.rw.grep leaked %q in %q", l, e2e)
					}
				}
				for _, w := range tc.want {
					if !strings.Contains(e2e, w) {
						t.Fatalf("lib.rw.grep missing %q in %q", w, e2e)
					}
				}
			})
		}
	})
}
