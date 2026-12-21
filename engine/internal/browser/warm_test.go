package browser

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"test-warden/internal/auth"
)

const moduleSetJS = `odoo.define('@web/../tests/_framework/module_set.hoot', [], function (require) {
__exports.runTests = runTests; async function runTests(options) {
    const { suites } = await dryRun(() => describeDrySuite(fileSuffix, testModuleNames));
    const moduleNamesBySuitePath = new Map(
    return __exports;
});`

func TestPatchWarm(t *testing.T) {
	const bundle = "http://localhost:8069/web/assets/debug/web.assets_unit_tests.js"
	patched := string(patchWarm(bundle, []byte(moduleSetJS)))
	park := strings.Index(patched, "return wardenPark(suites, testModuleNames, fileSuffix);")
	if park < 0 || park > strings.Index(patched, "const moduleNamesBySuitePath") || park < strings.Index(patched, "await dryRun(") {
		t.Fatalf("the park call is not between the dry run and the file loop:\n%s", patched)
	}
	if define := strings.Index(patched, "function wardenPark("); define < 0 || define > strings.Index(patched, "__exports.runTests") {
		t.Fatalf("wardenPark is not defined in the module:\n%s", patched)
	}

	unchanged := map[string]struct{ url, body string }{
		"not a bundle":   {"http://localhost:8069/web/tests", moduleSetJS},
		"a stylesheet":   {"http://localhost:8069/web/assets/debug/web.assets_unit_tests.css", moduleSetJS},
		"other module":   {bundle, strings.Replace(moduleSetJS, "module_set.hoot", "other", 1)},
		"anchor is gone": {bundle, strings.Replace(moduleSetJS, "moduleNamesBySuitePath", "byPath", 1)},
	}
	for name, c := range unchanged {
		if got := string(patchWarm(c.url, []byte(c.body))); got != c.body {
			t.Errorf("%s: patched, want unchanged", name)
		}
	}
}

func TestStampsFresh(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("If-None-Match") == `"v2"` {
			writer.WriteHeader(http.StatusNotModified)
			return
		}
		writer.Header().Set("ETag", `"v2"`)
		writer.Write([]byte("bundle"))
	}))
	defer server.Close()
	cookie := &auth.Cookie{Name: "session_id", Value: "s3cr3t"}
	bundle := server.URL + "/web/assets/debug/web.assets_unit_tests.js"
	if !StampsFresh(map[string]string{bundle: `"v2"`}, cookie) {
		t.Error("same ETag: stale, want fresh")
	}
	if StampsFresh(map[string]string{bundle: `"v1"`}, cookie) {
		t.Error("other ETag: fresh, want stale")
	}
	if StampsFresh(nil, cookie) {
		t.Error("no stamps: fresh, want stale")
	}
}
