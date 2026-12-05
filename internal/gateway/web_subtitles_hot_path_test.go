package gateway

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
)

// The per-source json.Marshal + json.Unmarshal existed only to fill
// transcode.MediaSource. The direct decode must accept, reject and produce
// exactly what the round trip did on the handler's own json.Number input, or an
// Emby Web response would change behaviour.
func TestWebSubtitleSourceDecodeMatchesRoundTrip(t *testing.T) {
	cases := []struct{ name, raw string }{
		{"plain", `{"Id":"a","Size":10,"RunTimeTicks":20,"MediaStreams":[]}`},
		{"explicit null default subtitle", `{"Id":"a","DefaultSubtitleStreamIndex":null}`},
		{"default subtitle present", `{"Id":"a","DefaultSubtitleStreamIndex":2}`},
		{"null size and name", `{"Id":"a","Size":null,"Name":null,"Container":null}`},
		{"lowercase keys", `{"id":"a","size":5}`},
		{"non-string name", `{"Id":"a","Size":16,"Name":7}`},
		{"non-string container", `{"Id":"a","Size":16,"Container":["mkv"]}`},
		{"string stream index", `{"Id":"a","MediaStreams":[{"Index":"0","Type":"Video"}]}`},
		{"fractional stream index", `{"Id":"a","MediaStreams":[{"Index":1.5}]}`},
		{"null stream index", `{"Id":"a","MediaStreams":[{"Index":null,"Type":"Video"}]}`},
		{"subtitles", `{"Id":"a","DefaultSubtitleStreamIndex":2,"MediaStreams":[{"Index":0,"Type":"Video","Codec":"h264"},{"Index":2,"Type":"Subtitle","Codec":"subrip","IsExternal":true}]}`},
		{"non-object stream", `{"Id":"a","MediaStreams":["junk"]}`},
		{"streams not a list", `{"Id":"a","MediaStreams":"not-a-list"}`},
		{"non-string header", `{"Id":"a","RequiredHttpHeaders":{"X-A":1}}`},
		{"null header value", `{"Id":"a","RequiredHttpHeaders":{"X-A":null}}`},
		{"non-object headers", `{"Id":"a","RequiredHttpHeaders":"x"}`},
		{"null stream entry", `{"Id":"a","MediaStreams":[null]}`},
		{"non-canonical streams key", `{"Id":"a","mediastreams":[{"index":3,"type":"Subtitle"}]}`},
		{"non-bool IsExternal", `{"Id":"a","MediaStreams":[{"IsExternal":"true"}]}`},
		{"null IsExternal", `{"Id":"a","MediaStreams":[{"IsExternal":null}]}`},
		{"empty id", `{"Id":"","Size":1}`},
		{"colliding container", `{"Id":"a","Container":"mkv","container":"mp4"}`},
		{"colliding id empty", `{"Id":"a","id":""}`},
		{"colliding empty id", `{"Id":"","id":"b"}`},
		{"colliding size", `{"Id":"a","Size":10,"size":20}`},
		{"null scalar aliases preserve values", `{"Id":"a","id":null,"Size":10,"size":null,"Container":"mkv","container":null}`},
		{"colliding headers merge", `{"Id":"a","RequiredHttpHeaders":{"X-A":"1"},"requiredhttpheaders":{"X-B":"2"}}`},
		{"colliding headers null clear", `{"Id":"a","RequiredHttpHeaders":{"X-A":"1"},"requiredhttpheaders":null}`},
		{"colliding malformed alias", `{"Id":"a","Size":10,"size":"bad"}`},
		{"colliding malformed scalar", `{"Id":"a","Container":"mkv","container":123}`},
		{"colliding streams template", `{"Id":"a","MediaStreams":[{"Index":0,"Type":"Video","IsExternal":true,"isexternal":"bad"}]}`},
		{"overlapping streams preserve earlier fields", `{"Id":"a","MediaStreams":[{"Index":3,"Type":"Subtitle","IsExternal":true},{"Index":4,"Codec":"subrip"}],"mediastreams":[{"Codec":"ass","Index":null,"IsExternal":null,"isexternal":null},null]}`},
		{"later streams reuse entries after truncation", `{"Id":"a","MEDIASTREAMS":[{"Index":3},{"Index":4}],"MediaStreams":[null],"mediastreams":[null,{"Codec":"ass"},null]}`},
		{"empty streams discard previous entries", `{"Id":"a","MEDIASTREAMS":[{"Index":3}],"MediaStreams":[],"mediastreams":[null]}`},
		{"colliding default null", `{"Id":"a","DefaultSubtitleStreamIndex":2,"defaultsubtitlestreamindex":null}`},
	}
	// compare projects the consumed fields into a comparable value.
	compare := func(m transcode.MediaSource) [9]any {
		var def any
		if m.DefaultSubtitleStreamIndex != nil {
			def = *m.DefaultSubtitleStreamIndex
		}
		return [9]any{m.ID, m.Name, m.Container, m.DirectStreamURL, m.Size, m.RunTimeTicks, def, m.MediaStreams, m.RequiredHTTPHeaders}
	}
	upstream := testUpstreamSnapshot("https://upstream.invalid/emby")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var obj map[string]any
			if err := decodeEmbyJSON([]byte(tc.raw), &obj); err != nil {
				t.Fatal(err)
			}
			got, gotOK := webSubtitleMediaSource(obj)
			data, _ := json.Marshal(obj)
			var want transcode.MediaSource
			wantOK := json.Unmarshal(data, &want) == nil && want.ID != ""
			if gotOK != wantOK {
				t.Fatalf("accept=%v want=%v", gotOK, wantOK)
			}
			if !gotOK {
				return
			}
			if !reflect.DeepEqual(compare(got), compare(want)) {
				t.Fatalf("got %+v want %+v", got, want)
			}
			// The source key derived from the decode must match the old one.
			if left, right := subtitleSourceKey(upstream, "item", got), subtitleSourceKey(upstream, "item", want); left != right {
				t.Fatalf("source key %q want %q", left, right)
			}
		})
	}
}
