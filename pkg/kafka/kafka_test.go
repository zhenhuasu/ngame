package kafka

import "testing"

// TestParseConfig 验证 Kafka 可靠性参数解析：默认 all/snappy，非法值报错。
func TestParseConfig(t *testing.T) {
	cases := []struct {
		in      string
		wantErr bool
	}{
		{"", false},
		{"all", false},
		{"ALL", false},
		{"leader", false},
		{"none", false},
		{"invalid", true},
	}
	for _, tc := range cases {
		_, err := parseRequiredAcks(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("parseRequiredAcks(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
		}
	}
	for _, s := range []string{"", "snappy", "gzip", "lz4", "zstd", "none"} {
		if _, err := parseCompression(s); err != nil {
			t.Fatalf("parseCompression(%q): %v", s, err)
		}
	}
	if _, err := parseCompression("brotli"); err == nil {
		t.Fatal("unsupported compression should fail")
	}
}
