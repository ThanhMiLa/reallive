package jobs

import "testing"

func TestIsAllowedMediamtxPlaybackURL(t *testing.T) {
	const (
		base    = "http://media-server:8888"
		session = "22222222-2222-4222-8222-222222222222"
		valid   = base + "/live/" + session + "/index.m3u8"
	)

	t.Run("accepts exact configured MediaMTX origin and session path", func(t *testing.T) {
		if !IsAllowedMediamtxPlaybackURL(valid, session, base) {
			t.Fatalf("expected %q to be allowed for base %q", valid, base)
		}
		if !IsAllowedMediamtxPlaybackURL(valid, session, base+"/") {
			t.Fatalf("expected %q to be allowed for base %q", valid, base+"/")
		}
		if !IsAllowedMediamtxPlaybackURL("HTTP://MEDIA-SERVER:8888/live/"+session+"/index.m3u8", session, base) {
			t.Fatalf("expected case-insensitive scheme and host to be allowed")
		}
		if !IsAllowedMediamtxPlaybackURL("http://media-server:80/live/"+session+"/index.m3u8", session, "http://media-server") {
			t.Fatalf("expected default http port equivalence to be allowed")
		}
		if !IsAllowedMediamtxPlaybackURL("https://media-server:443/live/"+session+"/index.m3u8", session, "https://media-server") {
			t.Fatalf("expected default https port equivalence to be allowed")
		}
	})

	t.Run("rejects different host, port, protocol or session path", func(t *testing.T) {
		cases := []struct {
			name string
			url  string
		}{
			{"different session", "http://media-server:8888/live/33333333-3333-4333-8333-333333333333/index.m3u8"},
			{"different host", "http://127.0.0.1:8888/live/" + session + "/index.m3u8"},
			{"extra port", base + ":9999/live/" + session + "/index.m3u8"},
			{"different port", "http://media-server:9999/live/" + session + "/index.m3u8"},
			{"different protocol", "https://media-server:8888/live/" + session + "/index.m3u8"},
			{"extra path segment", valid + "/extra"},
			{"path traversal", base + "/live/../live/" + session + "/index.m3u8"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if IsAllowedMediamtxPlaybackURL(tc.url, session, base) {
					t.Fatalf("expected %q to be rejected", tc.url)
				}
			})
		}
	})

	t.Run("rejects prefix attacks and non-origin URLs", func(t *testing.T) {
		cases := []struct {
			name string
			url  string
		}{
			{"host prefix attack", "http://media-server:8888.evil.example/live/" + session + "/index.m3u8"},
			{"credentials", "http://user:password@media-server:8888/live/" + session + "/index.m3u8"},
			{"empty credentials marker", "http://@media-server:8888/live/" + session + "/index.m3u8"},
			{"query string", valid + "?token=arbitrary"},
			{"empty query marker", valid + "?"},
			{"fragment", valid + "#fragment"},
			{"not a url", "not-a-url"},
			{"file scheme", "file:///tmp/live/index.m3u8"},
			{"percent encoded path", base + "/live/%322222222-2222-4222-8222-222222222222/index.m3u8"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if IsAllowedMediamtxPlaybackURL(tc.url, session, base) {
					t.Fatalf("expected %q to be rejected", tc.url)
				}
			})
		}
	})

	t.Run("rejects invalid base URLs", func(t *testing.T) {
		cases := []struct {
			name    string
			url     string
			baseURL string
		}{
			{"base with path", "http://media-server:8888/live/live/" + session + "/index.m3u8", base + "/live"},
			{"base with query", valid, base + "?x=1"},
			{"base with fragment", valid, base + "#frag"},
			{"base with credentials", valid, "http://user:pass@media-server:8888"},
			{"base not http", valid, "ftp://media-server:8888"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if IsAllowedMediamtxPlaybackURL(tc.url, session, tc.baseURL) {
					t.Fatalf("expected base %q to be rejected", tc.baseURL)
				}
			})
		}
	})
}
