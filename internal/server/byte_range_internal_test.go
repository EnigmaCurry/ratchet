package server

import "testing"

func TestParseByteRange(t *testing.T) {
	cases := []struct {
		hdr       string
		size      int64
		start     int64
		length    int64
		wantState byteRangeResult
	}{
		{"bytes=0-9", 100, 0, 10, byteRangeOK},
		{"bytes=5-", 100, 5, 95, byteRangeOK},
		{"bytes=-4", 100, 96, 4, byteRangeOK},
		{"bytes=-500", 100, 0, 100, byteRangeOK},
		{"bytes=90-1000", 100, 90, 10, byteRangeOK},
		{"bytes=99-99", 100, 99, 1, byteRangeOK},
		{"BYTES=0-0", 100, 0, 1, byteRangeOK},
		{" bytes= 3 - 4 ", 100, 3, 2, byteRangeOK},
		{"bytes=0-1", 2, 0, 2, byteRangeOK},
		{"bytes=100-", 100, 0, 0, byteRangeUnsatisfiable},
		{"bytes=100-200", 100, 0, 0, byteRangeUnsatisfiable},
		{"bytes=10-5", 100, 0, 0, byteRangeUnsatisfiable},
		{"bytes=-0", 100, 0, 0, byteRangeUnsatisfiable},
		{"bytes=0-", 0, 0, 0, byteRangeUnsatisfiable},
		{"bytes=-5", 0, 0, 0, byteRangeUnsatisfiable},
		{"bytes=0-0", 0, 0, 0, byteRangeUnsatisfiable},
		{"bytes=0-1, 2-3", 100, 0, 0, byteRangeIgnore},
		{"bytes=0-1,", 100, 0, 0, byteRangeIgnore},
		{"items=0-1", 100, 0, 0, byteRangeIgnore},
		{"bytes=", 100, 0, 0, byteRangeIgnore},
		{"bytes=-", 100, 0, 0, byteRangeIgnore},
		{"bytes=abc-", 100, 0, 0, byteRangeIgnore},
		{"bytes=1-x", 100, 0, 0, byteRangeIgnore},
		{"bytes=+1-2", 100, 0, 0, byteRangeIgnore},
		{"bytes=-+3", 100, 0, 0, byteRangeIgnore},
		{"bytes=5", 100, 0, 0, byteRangeIgnore},
		{"bytes=99999999999999999999-", 100, 0, 0, byteRangeIgnore},
		{"bytes", 100, 0, 0, byteRangeIgnore},
		{"", 100, 0, 0, byteRangeIgnore},
	}
	for _, tc := range cases {
		start, length, state := parseByteRange(tc.hdr, tc.size)
		if state != tc.wantState {
			t.Errorf("parseByteRange(%q, %d) state = %d, want %d", tc.hdr, tc.size, state, tc.wantState)
			continue
		}
		if state == byteRangeOK && (start != tc.start || length != tc.length) {
			t.Errorf("parseByteRange(%q, %d) = (%d, %d), want (%d, %d)", tc.hdr, tc.size, start, length, tc.start, tc.length)
		}
	}
}

func TestServedFileMIME(t *testing.T) {
	cases := map[string]struct {
		ct     string
		inline bool
	}{
		"a.mp4":      {"video/mp4", true},
		"a.M4V":      {"video/mp4", true},
		"a.webm":     {"video/webm", true},
		"a.MOV":      {"video/quicktime", true},
		"a.ogv":      {"video/ogg", true},
		"a.mkv":      {"video/x-matroska", true},
		"a.png":      {"image/png", true},
		"a.svg":      {"image/svg+xml", true},
		"a.html":     {"application/octet-stream", false},
		"a.js":       {"application/octet-stream", false},
		"a.txt":      {"application/octet-stream", false},
		"a.unknown":  {"application/octet-stream", false},
		"noext":      {"application/octet-stream", false},
		"a.mp4.html": {"application/octet-stream", false},
	}
	for name, want := range cases {
		ct, inline := servedFileMIME(name)
		if ct != want.ct || inline != want.inline {
			t.Errorf("servedFileMIME(%q) = (%q, %v), want (%q, %v)", name, ct, inline, want.ct, want.inline)
		}
	}
	// Video types must not leak into mediaMIME (used for chat media and the
	// image-kind classification in /workspace/view).
	if _, ok := mediaMIME("clip.mp4"); ok {
		t.Fatal("mediaMIME must not classify .mp4 as an image")
	}
}
