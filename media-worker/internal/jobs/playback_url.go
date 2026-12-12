package jobs

import (
	"net"
	"net/url"
	"strconv"
	"strings"
)

// IsAllowedMediamtxPlaybackURL verifies that playbackURL strictly matches the
// configured HLS edge/MediaMTX origin and points to /live/{sessionID}/index.m3u8
// without credentials, query parameters, or fragments.
func IsAllowedMediamtxPlaybackURL(playbackURL, sessionID, configuredBaseURL string) bool {
	if sessionID == "" || strings.ContainsAny(sessionID, "/\\?#") {
		return false
	}

	source, err := url.Parse(playbackURL)
	if err != nil {
		return false
	}

	base, err := url.Parse(configuredBaseURL)
	if err != nil {
		return false
	}

	baseOrigin, ok := normalizedOrigin(base)
	if !ok {
		return false
	}
	if base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || base.RawFragment != "" {
		return false
	}
	if base.RawPath != "" || (base.Path != "" && base.Path != "/") {
		return false
	}

	sourceOrigin, ok := normalizedOrigin(source)
	if !ok {
		return false
	}
	if source.User != nil || source.RawQuery != "" || source.ForceQuery || source.Fragment != "" || source.RawFragment != "" {
		return false
	}
	if sourceOrigin != baseOrigin {
		return false
	}

	expectedPath := "/live/" + sessionID + "/index.m3u8"
	return source.RawPath == "" && source.Path == expectedPath
}

func normalizedOrigin(u *url.URL) (string, bool) {
	if u == nil || u.Opaque != "" || u.Host == "" {
		return "", false
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}

	if !strings.HasPrefix(u.Host, "[") && strings.Count(u.Host, ":") > 1 {
		return "", false
	}

	host := strings.ToLower(u.Hostname())
	if host == "" || strings.ContainsAny(host, " \t\r\n@") {
		return "", false
	}

	rawPort := u.Port()
	var effectivePort string
	if rawPort == "" {
		if scheme == "http" {
			effectivePort = "80"
		} else {
			effectivePort = "443"
		}
	} else {
		portNum, err := strconv.Atoi(rawPort)
		if err != nil || portNum < 0 || portNum > 65535 {
			return "", false
		}
		effectivePort = strconv.Itoa(portNum)
	}

	return scheme + "://" + net.JoinHostPort(host, effectivePort), true
}
