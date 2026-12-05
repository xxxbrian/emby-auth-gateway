package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRewriteMediaReference(t *testing.T) {
	rw := testResponseRewriter("https://backend.example.com:443/emby/")
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"backend default port", "https://backend.example.com/emby/Videos/a/stream?api_key=backend-token#part", "/Videos/a/stream?api_key=gateway-token#part"},
		{"alias root", "https://cdn.example.com/Videos/a/stream?x=backend-token", "/Videos/a/stream?x=gateway-token&api_key=gateway-token"},
		{"alias mediabrowser", "https://cdn.example.com/mediabrowser/Audio/a/stream", "/Audio/a/stream?api_key=gateway-token"},
		{"gateway idempotent", "https://media.example.com/emby/Videos/a/stream?api_key=backend-token", "/Videos/a/stream?api_key=gateway-token"},
		{"relative owned", "/Videos/a/stream?api_key=backend-token", "/Videos/a/stream?api_key=gateway-token"},
		{"base relative owned", "/emby/Videos/a/stream?api_key=backend-token", "/Videos/a/stream?api_key=gateway-token"},
		{"mixed case base", "/EmBy/Videos/a/stream", "/Videos/a/stream?api_key=gateway-token"},
		{"external token rejected", "https://outside.example.com/file.mp4?api_key=backend-token&x=keep", ""},
		{"userinfo", "https://user@backend.example.com/emby/Videos/a/stream", "https://user@backend.example.com/emby/Videos/a/stream"},
		{"prefix confusion", "https://backend.example.com/embyfoo/Videos/a/stream", "https://backend.example.com/embyfoo/Videos/a/stream"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if got := rw.rewriteMediaReference(tt.in, false); got != tt.want {
				t.Fatalf("rewriteMediaReference() = %q, want %q", got, tt.want)
			}
		})
	}

	absolute := rw.rewriteMediaReference("https://backend.example.com/emby/Videos/a/stream?api_key=backend-token", true)
	if absolute != "https://media.example.com/emby/Videos/a/stream?api_key=gateway-token" {
		t.Fatalf("absolute = %q", absolute)
	}
	rewritten := rw.rewriteJSONValue(map[string]any{"DirectStreamUrl": "https://outside.example.com/file?api_key=backend-token"}).(map[string]any)
	if got := rewritten["DirectStreamUrl"]; got != "" {
		t.Fatalf("external media field = %q", got)
	}
}

func TestResponseURLRewritesUseCapturedSnapshotAfterRuntimeChange(t *testing.T) {
	rw := testResponseRewriter("https://backend.example.com/emby")
	changedRuntime := testResponseUpstreamSnapshot("https://mutated.example.com/other")

	const publicBase = "https://gateway.example.com/emby"
	rw.publicBase = publicBase
	input := "https://backend.example.com/emby/Videos/backend-user/stream?api_key=backend-token&UserId=backend-user&ServerId=backend-server"
	want := "/Videos/backend-user/stream?UserId=gateway-user&ServerId=gateway-server&api_key=gateway-token"
	if got := rw.rewriteMediaReference(input, false); got != want {
		t.Fatalf("media rewrite = %q, want %q", got, want)
	}
	if got := rw.rewriteM3U8Reference(input, "/Videos/a/master.m3u8"); got != publicBase+want {
		t.Fatalf("m3u8 rewrite = %q", got)
	}
	if got := rw.rewriteResponseLocation(input, "/Items/a"); got != publicBase+want {
		t.Fatalf("location rewrite = %q", got)
	}
	rewritten := rw.rewriteJSONValue(map[string]any{
		"AccessToken": "backend-token",
		"UserId":      "backend-user",
		"ServerId":    "backend-server",
		"Name":        "Title mentioning backend-user and backend-server with backend-token",
	}).(map[string]any)
	if rewritten["AccessToken"] != "gateway-token" || rewritten["UserId"] != "gateway-user" || rewritten["ServerId"] != "gateway-server" ||
		rewritten["Name"] != "Title mentioning backend-user and backend-server with [redacted]" {
		t.Fatalf("structured JSON rewrite = %#v", rewritten)
	}
	if strings.Contains(strings.Join([]string{rw.rewriteMediaReference(input, false), rw.rewriteM3U8Reference(input, "/Videos/a/master.m3u8"), rw.rewriteResponseLocation(input, "/Items/a")}, " "), changedRuntime.baseURL) {
		t.Fatal("response rewrite used a later runtime")
	}
}

func TestRewriteM3U8MediaReferences(t *testing.T) {
	rw := testResponseRewriter("https://backend.example.com/emby")
	input := "seg.ts?api_key=backend-token\r\n/Videos/a/root.ts?api_key=backend-token\r\n/emby/Videos/a/base.ts?api_key=backend-token\r\n#EXT-X-KEY:METHOD=AES-128,URI=\"keys/key?api_key=backend-token\"\r\n"
	got := string(rw.rewriteM3U8([]byte(input), "/Videos/a/master.m3u8"))
	want := "https://media.example.com/emby/Videos/a/seg.ts?api_key=gateway-token\r\nhttps://media.example.com/emby/Videos/a/root.ts?api_key=gateway-token\r\nhttps://media.example.com/emby/Videos/a/base.ts?api_key=gateway-token\r\n#EXT-X-KEY:METHOD=AES-128,URI=\"https://media.example.com/emby/Videos/a/keys/key?api_key=gateway-token\"\r\n"
	if got != want {
		t.Fatalf("playlist = %q, want %q", got, want)
	}
}

func TestRewriteResponseLocation(t *testing.T) {
	rw := testResponseRewriter("https://backend.example.com/emby")
	cases := []struct{ in, want string }{
		{"https://backend.example.com/emby/Items/a?api_key=backend-token", "https://media.example.com/emby/Items/a"},
		{"/emby/Items/a?api_key=backend-token", "https://media.example.com/emby/Items/a"},
		{"next?api_key=backend-token", "https://media.example.com/emby/Items/next"},
		{"?x=backend-token", "https://media.example.com/emby/Items/a?x=gateway-token"},
		{"/Users/u", "https://media.example.com/emby/Users/u"},
		{"https://cdn.example.com/emby/Items/a?api_key=backend-token", ""},
	}
	for _, tt := range cases {
		if got := rw.rewriteResponseLocation(tt.in, "/Items/a"); got != tt.want {
			t.Fatalf("location %q = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestProxyResponseHeadersRewriteLocations(t *testing.T) {
	session := testSession()
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{
		"Location":         []string{"https://backend.example.com/emby/Items/a?api_key=backend-token"},
		"Content-Location": []string{"/emby/Items/b?api_key=backend-token"},
	}}
	req := lifecycleGatewayRequest("/emby/Items/a")
	server := &Server{cfg: Config{GatewayServerID: "gateway-server", PublicBaseURL: "https://media.example.com/emby"}}
	ex := server.testExchange(httptest.NewRecorder(), req, "/Items/a", session)
	ex.upstream, ex.clientToken = testResponseUpstreamSnapshot("https://backend.example.com/emby"), "gateway-token"
	commitProxyResponseHeaders(ex, resp, proxyResponsePassthrough)
	dst := ex.w.Header()
	if got := dst.Get("Location"); got != "https://media.example.com/emby/Items/a" {
		t.Fatalf("Location = %q", got)
	}
	if got := dst.Get("Content-Location"); got != "https://media.example.com/emby/Items/b" {
		t.Fatalf("Content-Location = %q", got)
	}
}

func TestForeignAliasMediaURLComposesOnceWithGatewayBase(t *testing.T) {
	rw := testResponseRewriter("https://backend.example.com/emby")
	value := rw.rewriteJSONValue(map[string]any{"DirectStreamUrl": "https://cdn.example.com/emby/videos/item/stream?api_key=backend-token"}).(map[string]any)
	media := value["DirectStreamUrl"].(string)
	composed := "/emby" + media
	if media != "/videos/item/stream?api_key=gateway-token" || composed != "/emby/videos/item/stream?api_key=gateway-token" || strings.Contains(composed, "/emby/https://") {
		t.Fatalf("media/composed = %q/%q", media, composed)
	}
}

func TestSameOriginMediaBaseVariants(t *testing.T) {
	cases := []struct{ base, in, want string }{
		{"https://backend.example.com", "https://backend.example.com/emby/Videos/a/stream", "/Videos/a/stream?api_key=gateway-token"},
		{"https://backend.example.com/emby", "https://backend.example.com/Videos/a/stream", "/Videos/a/stream?api_key=gateway-token"},
		{"https://backend.example.com/mediabrowser", "https://backend.example.com/EmBy/Videos/a/stream", "/Videos/a/stream?api_key=gateway-token"},
		{"https://backend.example.com/emby", "https://backend.example.com/embyfoo/Videos/a/stream", "https://backend.example.com/embyfoo/Videos/a/stream"},
	}
	for _, tt := range cases {
		if got := testResponseRewriter(tt.base).rewriteMediaReference(tt.in, false); got != tt.want {
			t.Fatalf("base=%q input=%q got=%q want=%q", tt.base, tt.in, got, tt.want)
		}
	}
}

func TestSameOriginVariantsHaveOneGatewayBaseInHLSAndLocations(t *testing.T) {
	for _, backendBase := range []string{"https://backend.example.com", "https://backend.example.com/emby", "https://backend.example.com/mediabrowser"} {
		rw := testResponseRewriter(backendBase)
		input := "https://backend.example.com/emby/Videos/a/stream?api_key=backend-token"
		want := "https://media.example.com/emby/Videos/a/stream?api_key=gateway-token"
		if got := rw.rewriteM3U8Reference(input, "/Videos/a/master.m3u8"); got != want {
			t.Fatalf("hls base=%q got=%q", backendBase, got)
		}
		if got := rw.rewriteResponseLocation(input, "/Items/a"); got != want {
			t.Fatalf("location base=%q got=%q", backendBase, got)
		}
	}
}

func TestSpecializedReferencesNeverLeakBackendToken(t *testing.T) {
	rw := testResponseRewriter("https://backend.example.com/emby")
	inputs := []string{
		"https://outside.example.com/Videos/a?signature=backend-token",
		"https://outside.example.com/backend-token/Videos/a",
		"https://outside.example.com/Videos/a#backend-token",
		"unrecognized?api_key=backend-token",
		"https://outside.example.com/Videos/a\r\nbackend-token",
	}
	for _, input := range inputs {
		jsonValue := rw.rewriteMediaReference(input, false)
		hlsValue := rw.rewriteM3U8Reference(input, "/Videos/a/master.m3u8")
		location := rw.rewriteResponseLocation(input, "/Items/a")
		for _, output := range []string{jsonValue, hlsValue, location} {
			if strings.Contains(output, rw.upstream.token) {
				t.Fatalf("backend token leaked for %q in %q", input, output)
			}
		}
	}
}

func TestOwnedReferencesRewriteIdentityQueryValues(t *testing.T) {
	rw := testResponseRewriter("https://backend.example.com/emby")
	input := "https://backend.example.com/emby/Videos/a/stream?UserId=backend-user&ServerId=backend-server&api_key=backend-token"
	wantRelative := "/Videos/a/stream?UserId=gateway-user&ServerId=gateway-server&api_key=gateway-token"
	if got := rw.rewriteMediaReference(input, false); got != wantRelative {
		t.Fatalf("json owned = %q", got)
	}
	wantAbsolute := "https://media.example.com/emby" + wantRelative
	if got := rw.rewriteM3U8Reference(input, "/Videos/a/master.m3u8"); got != wantAbsolute {
		t.Fatalf("hls owned = %q", got)
	}
	if got := rw.rewriteResponseLocation(input, "/Items/a"); got != wantAbsolute {
		t.Fatalf("location owned = %q", got)
	}
}

func TestConfiguredOriginResolverForNonMediaHLSAndLocations(t *testing.T) {
	cases := []struct{ base, input string }{
		{"https://backend.example.com", "https://backend.example.com/emby/Items/a"},
		{"https://backend.example.com/emby", "https://backend.example.com/Items/a"},
		{"https://backend.example.com/mediabrowser", "https://backend.example.com/mediabrowser/Items/a"},
	}
	for _, tt := range cases {
		rw := testResponseRewriter(tt.base)
		want := "https://media.example.com/emby/Items/a"
		if got := rw.rewriteM3U8Reference(tt.input, "/Videos/a/master.m3u8"); got != want+"?api_key=gateway-token" {
			t.Fatalf("hls base=%q got=%q", tt.base, got)
		}
		if got := rw.rewriteResponseLocation(tt.input, "/Items/a"); got != want {
			t.Fatalf("location base=%q got=%q", tt.base, got)
		}
	}
	noMatch := "https://backend.example.com/embyfoo/Items/a"
	if got := testResponseRewriter("https://backend.example.com/emby").rewriteResponseLocation(noMatch, "/Items/a"); got != noMatch {
		t.Fatalf("prefix confusion location = %q", got)
	}
}

func TestSpecializedReferenceDecodedTokenAndNetworkPathSafety(t *testing.T) {
	rw := testResponseRewriter("https://backend.example.com/emby")
	unsafe := []string{
		"https://user:backend-token@outside.example/a",
		"mailto:backend-token@example.com",
		"https://outside.example/%62ackend-token/a",
		"https://outside.example/a?x=%62ackend-token",
		"https://outside.example/a#%62ackend-token",
		"https://outside.example/%zzbackend-token",
		"//outside.example/a?x=backend-token",
	}
	for _, input := range unsafe {
		for _, output := range []string{
			rw.rewriteMediaReference(input, false),
			rw.rewriteM3U8Reference(input, "/Videos/a/master.m3u8"),
			rw.rewriteResponseLocation(input, "/Items/a"),
		} {
			if output != "" {
				t.Fatalf("unsafe %q produced %q", input, output)
			}
		}
	}
	for _, input := range []string{"https://outside.example/a", "//outside.example/a"} {
		if got := rw.rewriteMediaReference(input, false); got != input {
			t.Fatalf("harmless JSON external %q became %q", input, got)
		}
		if got := rw.rewriteM3U8Reference(input, "/Videos/a/master.m3u8"); got != input {
			t.Fatalf("harmless HLS external %q became %q", input, got)
		}
		if got := rw.rewriteResponseLocation(input, "/Items/a"); got != input {
			t.Fatalf("harmless location external %q became %q", input, got)
		}
	}
}

func TestRewriteOwnedQueryDoesNotMatchEmptySources(t *testing.T) {
	rw := proxyRewriter{session: testSession(), clientToken: "gateway-token", serverID: "gateway-server"}
	if got, ok := rw.rewriteOwnedQuery("foo=&UserId=&ServerId=", false); !ok || got != "foo=&UserId=&ServerId=" {
		t.Fatalf("empty sources rewrote query to %q", got)
	}
}

func TestOwnedResourceQueriesAreCanonicalizedWithoutReorderingSignedSegments(t *testing.T) {
	rw := testResponseRewriter("https://backend.example.com/emby")
	input := "/Videos/a/stream?sig=a%2Bb&api_key=stale&X-Emby-Token=&x=1&access_token=conflict&token=backend-token#part"
	want := "/Videos/a/stream?sig=a%2Bb&x=1&token=gateway-token&api_key=gateway-token#part"
	if got := rw.rewriteMediaReference(input, false); got != want {
		t.Fatalf("canonical resource query = %q, want %q", got, want)
	}
	cookieRewriter := rw
	cookieRewriter.clientToken = ""
	if got := cookieRewriter.rewriteMediaReference("/Videos/a/stream?sig=a%2Bb&api_key=stale", false); got != "/Videos/a/stream?sig=a%2Bb" {
		t.Fatalf("cookie resource query = %q", got)
	}
	if got := rw.rewriteMediaReference("/Videos/a/stream?API_KEY=keep&sig=a%2Bb", false); got != "/Videos/a/stream?API_KEY=keep&sig=a%2Bb&api_key=gateway-token" {
		t.Fatalf("mixed-case key was not preserved: %q", got)
	}
}

func TestMalformedOwnedResourceQueriesFailClosed(t *testing.T) {
	rw := testResponseRewriter("https://backend.example.com/emby")
	for _, output := range []string{
		rw.rewriteMediaReference("/Videos/a/stream?x=%zz", false),
		rw.rewriteM3U8Reference("https://backend.example.com/emby/Videos/a/stream?x=%zz", "/Videos/a/master.m3u8"),
		rw.rewriteResponseLocation("https://backend.example.com/emby/Videos/a/stream?x=%zz", "/Videos/a/master.m3u8"),
	} {
		if output != "" {
			t.Fatalf("malformed owned reference = %q, want empty", output)
		}
	}
}

func TestMalformedPercentEscapeFailsClosedBeforeTokenDecoding(t *testing.T) {
	rw := testResponseRewriter("https://backend.example.com/emby")
	const input = "https://outside.example/a?bad=%zz&x=%62ackend-token"
	for _, output := range []string{
		rw.rewriteMediaReference(input, false),
		rw.rewriteM3U8Reference(input, "/Videos/a/master.m3u8"),
		rw.rewriteResponseLocation(input, "/Items/a"),
	} {
		if output != "" || strings.Contains(output, rw.upstream.token) || strings.Contains(output, rw.clientToken) {
			t.Fatalf("unsafe reference output = %q", output)
		}
	}
	playlist := string(rw.rewriteM3U8([]byte(`#EXT-X-KEY:METHOD=AES-128,URI="`+input+`"`), "/Videos/a/master.m3u8"))
	if strings.Contains(playlist, rw.upstream.token) || strings.Contains(playlist, rw.clientToken) || playlist != `#EXT-X-KEY:METHOD=AES-128,URI=""` {
		t.Fatalf("unsafe HLS URI attribute = %q", playlist)
	}
}

func TestCookieResponseRewriteDoesNotExposeGatewayToken(t *testing.T) {
	rw := testResponseRewriter("https://backend.example.com/emby")
	rw.clientToken = ""
	manifest := string(rw.rewriteM3U8([]byte("https://backend.example.com/emby/Videos/a/seg.ts?api_key=backend-token\n#EXT-X-KEY:URI=\"https://backend.example.com/emby/Videos/a/key?api_key=backend-token\""), "/Videos/a/master.m3u8"))
	if strings.Contains(manifest, rw.upstream.token) || strings.Contains(manifest, "gateway-token") || strings.Contains(manifest, "api_key=") {
		t.Fatalf("cookie manifest = %q", manifest)
	}
	location := rw.rewriteResponseLocation("https://backend.example.com/emby/Videos/a/seg.ts?api_key=backend-token", "/Videos/a/master.m3u8")
	if strings.Contains(location, rw.upstream.token) || strings.Contains(location, "gateway-token") || strings.Contains(location, "api_key=") {
		t.Fatalf("cookie location = %q", location)
	}
}

func testResponseRewriter(baseURL string) proxyRewriter {
	return proxyRewriter{session: testSession(), upstream: testResponseUpstreamSnapshot(baseURL),
		clientToken: "gateway-token", publicBase: "https://media.example.com/emby", serverID: "gateway-server"}
}

func testResponseUpstreamSnapshot(baseURL string) upstreamRequestSnapshot {
	return upstreamRequestSnapshot{baseURL: baseURL, serverID: "backend-server", userID: "backend-user", token: "backend-token", identity: backendIdentityForTest("backend-device")}
}
