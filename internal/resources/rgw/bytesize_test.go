package rgw

import "testing"

func TestParseByteSize(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    int64
		wantErr bool
	}{
		{name: "bare bytes", raw: "1073741824", want: 1073741824},
		{name: "quoted bytes", raw: "1073741824", want: 1073741824},
		{name: "zero", raw: "0", want: 0},
		{name: "unlimited sentinel", raw: "-1", want: -1},
		{name: "B unit", raw: "512B", want: 512},
		{name: "KiB", raw: "1KiB", want: 1024},
		{name: "MiB", raw: "1MiB", want: 1024 * 1024},
		{name: "GiB", raw: "1GiB", want: 1024 * 1024 * 1024},
		{name: "TiB", raw: "1TiB", want: 1 << 40},
		{name: "PiB", raw: "1PiB", want: 1 << 50},
		{name: "KB decimal", raw: "1KB", want: 1000},
		{name: "MB decimal", raw: "1MB", want: 1_000_000},
		{name: "GB decimal", raw: "1GB", want: 1_000_000_000},
		{name: "TB decimal", raw: "1TB", want: 1_000_000_000_000},
		{name: "PB decimal", raw: "1PB", want: 1_000_000_000_000_000},
		{name: "size with space", raw: "500 GiB", want: 500 * (1 << 30)},
		{name: "lowercase unit", raw: "2gib", want: 2 * (1 << 30)},
		{name: "empty", raw: "", wantErr: true},
		{name: "non-numeric", raw: "abc", wantErr: true},
		{name: "fractional unsupported", raw: "1.5GiB", wantErr: true},
		{name: "unknown unit", raw: "5XB", wantErr: true},
		{name: "below -1 bare", raw: "-2", wantErr: true},
		{name: "negative with unit", raw: "-1GiB", wantErr: true},
		{name: "overflow", raw: "9999999PiB", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseByteSize(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseByteSize(%q) = %d, want error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseByteSize(%q) unexpected error: %v", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("parseByteSize(%q) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}
