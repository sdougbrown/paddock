package config

import (
	"strings"
	"testing"
)

func TestLockedMiseDocuments(t *testing.T) {
	sha := "sha256:c213deb7454cb033be9527d98669d9daa8020ec7a24294fe14db7a282a65100f"
	url := "file:///paddock/prep/source/" + strings.TrimPrefix(sha, "sha256:")
	conf := `[tools."http:fixture"]
version = "1.2.3"
bin = "fixture"
url = "` + url + `"
checksum = "` + sha + `"
`
	lock := `lockfile_version = 3

[[tools."http:fixture"]]
version = "1.2.3"
backend = "http:fixture"
specifiers = ["1.2.3"]

[tools."http:fixture"."platforms.linux-x64"]
checksum = "` + sha + `"
url = "` + url + `"
`
	for _, tc := range []struct{ name, c, l, want string }{
		{"combined", conf, lock, ""},
		{"lock-only SHA", strings.ReplaceAll(conf, "checksum = \""+sha+"\"\n", ""), lock, ""},
		{"config-only SHA", conf, strings.ReplaceAll(lock, "checksum = \""+sha+"\"\n", ""), "checksum"},
		{"bad lock SHA", conf, strings.ReplaceAll(lock, sha, "sha256:"+strings.Repeat("0", 64)), "checksum"},
		{"bad config SHA", strings.ReplaceAll(conf, sha, "sha256:"+strings.Repeat("0", 64)), lock, "checksum"},
		{"stale", strings.ReplaceAll(conf, "1.2.3", "2.0.0"), lock, "stale"},
		{"wrong target", conf, strings.ReplaceAll(lock, "linux-x64", "linux-arm64"), "target"},
		{"missing config URL", strings.ReplaceAll(conf, "url = \""+url+"\"\n", ""), lock, "URLs"},
		{"missing lock URL", conf, strings.ReplaceAll(lock, "url = \""+url+"\"\n", ""), "URLs"},
		{"mismatched config URL", strings.ReplaceAll(conf, url, url+"x"), lock, "URLs"},
		{"mismatched lock URL", conf, strings.ReplaceAll(lock, url, url+"x"), "URLs"},
		{"wrong offline path", strings.ReplaceAll(conf, url, "file:///tmp/local"), strings.ReplaceAll(lock, url, "file:///tmp/local"), "authorized"},
		{"credential-bearing source", strings.ReplaceAll(conf, url, "https://user:secret@mirror.example.org/archive"), strings.ReplaceAll(lock, url, "https://user:secret@mirror.example.org/archive"), "authorized"},
		{"executable config", conf + "\n[hooks]\npostinstall = 'run unauthorized command'\n", lock, "unknown key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeMise("mise.toml", []byte(tc.c), []byte(tc.l), "linux-x64", []string{"mirror.example.org"})
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "user:secret") {
					t.Fatalf("expected safe %q refusal, got %v", tc.want, err)
				}
				return
			}
			if err != nil || len(got) != 1 || got[0].Locked != "1.2.3" || got[0].Requested != "1.2.3" || got[0].Checksum != sha {
				t.Fatalf("lock parse: %+v %v", got, err)
			}
		})
	}
	t.Run("unknown target", func(t *testing.T) {
		got, err := DecodeMise("mise.toml", []byte(conf), []byte(lock), "", nil)
		if err != nil || len(got) != 1 || got[0].Locked != "1.2.3" || got[0].Checksum != "" || got[0].URL != "" {
			t.Fatalf("unknown target must not select an artifact: %+v %v", got, err)
		}
		for _, bad := range []string{strings.Replace(lock, `specifiers = ["1.2.3"]`, `specifiers = ["9.0.0"]`, 1), lock + "unexpected = 'invalid'\n"} {
			if _, err := DecodeMise("mise.toml", []byte(conf), []byte(bad), "", nil); err == nil {
				t.Fatal("unknown target skipped lock structure validation")
			}
		}
	})
}
