// Warm pages: the test bundle is patched so that a page can park after its dry run and run
// tests again on demand (warm.js), and the bundles a page loaded are stamped with their ETags
// to tell later whether the server still serves the same code.

package browser

import (
	_ "embed"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/go-rod/rod/lib/proto"

	"test-warden/internal/auth"
)

//go:embed warm.js
var warmJS string

// WarmFlagJS, evaluated before a page loads, makes the patched bundle park the page.
const WarmFlagJS = "window.__WARDEN_WARM__ = true;"

const (
	warmModuleAnchor = "odoo.define('@web/../tests/_framework/module_set.hoot'"
	warmParkAnchor   = "    const moduleNamesBySuitePath = new Map("
	warmDefineAnchor = "__exports.runTests = runTests;"
)

var warmPatched atomic.Bool

// WarmPatched tells whether a bundle of this process got warm.js: false when Odoo's
// module_set.hoot changed and its anchors are gone, or no bundle was downloaded yet.
func WarmPatched() bool {
	return warmPatched.Load()
}

// Returns body with warm.js in module_set.hoot when url is a script bundle that holds it, body
// itself otherwise. The patch does nothing on a page without WarmFlagJS.
func patchWarm(url string, body []byte) []byte {
	if !strings.Contains(url, "/web/assets/") || !strings.HasSuffix(strings.SplitN(url, "?", 2)[0], ".js") {
		return body
	}
	text := string(body)
	start := strings.Index(text, warmModuleAnchor)
	if start < 0 {
		return body
	}
	park := strings.Index(text[start:], warmParkAnchor)
	define := strings.Index(text[start:], warmDefineAnchor)
	if park < 0 || define < 0 || define > park {
		return body
	}
	park, define = start+park, start+define
	warmPatched.Store(true)
	return []byte(text[:define] + warmJS + "\n" + text[define:park] +
		"    if (window.__WARDEN_WARM__) {\n        return wardenPark(suites, testModuleNames, fileSuffix);\n    }\n" +
		text[park:])
}

// AssetStamps returns the ETag of each bundle in the cache, by URL.
func AssetStamps() map[string]string {
	globalCache.mu.Lock()
	defer globalCache.mu.Unlock()
	stamps := map[string]string{}
	for key, entry := range globalCache.entries {
		if !strings.Contains(key, "/web/assets/") {
			continue
		}
		if etag := headerValue(entry.headers, "ETag"); etag != "" {
			stamps[key] = etag
		}
	}
	return stamps
}

// StampsFresh tells whether the server still answers 304 for every stamped bundle.
func StampsFresh(stamps map[string]string, cookie *auth.Cookie) bool {
	if len(stamps) == 0 {
		return false
	}
	for url, etag := range stamps {
		request, err := http.NewRequest("GET", url, nil)
		if err != nil {
			return false
		}
		request.Header.Set("If-None-Match", etag)
		request.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
		response, err := downloadClient.Do(request)
		if err != nil {
			return false
		}
		response.Body.Close()
		if response.StatusCode != http.StatusNotModified {
			return false
		}
	}
	return true
}

func headerValue(headers []*proto.FetchHeaderEntry, name string) string {
	for _, header := range headers {
		if strings.EqualFold(header.Name, name) {
			return header.Value
		}
	}
	return ""
}
