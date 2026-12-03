package cli

import (
	"strings"
	"testing"
)

func TestStderrTail(t *testing.T) {
	const begin, end = "-----BEGIN RSA PRIVATE KEY-----", "-----END RSA PRIVATE KEY-----"
	const block = begin + "\nMIIEabc\n" + end
	for _, test := range []struct{ name, input, want string }{
		{"after block", "ok line\n" + block + "\nfinal error\n", "final error"},
		{"block last", "ok line\n" + block + "\n", ""},
		{"unfinished block", "ok line\n" + begin + "\nMIIEabc\n", ""},
		{"unfinished partial", "ok line\n" + begin + "\nMIIEabc", ""},
		{"reopened block", end + " " + begin + "\nMIIEabc", ""},
		{"reopened then closed", end + " " + begin + "\nMIIEabc\n" + end + "\nfinal error", "final error"},
		{"single-line block", begin + " " + end + "\nfinal error", "final error"},
		{"key marker clears", "ok line\n" + end, ""},
		{"token clears", "ok line\ncontains literal-token", ""},
		{"blank keeps", "ok line\n \t\n\r", "ok line"},
		{"partial replaces", "ok line\nfinal error", "final error"},
		{"invalid utf8 clears", "ok line\n\xff", ""},
		{"limit", strings.Repeat("x", 4096) + "\nfinal error", "final error"},
		{"oversize disables", "ok line\n" + strings.Repeat("x", 4097) + "\nfinal error", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, width := range []int{len(test.input), 1} {
				tail := stderrTail{token: "literal-token"}
				for offset := 0; offset < len(test.input); offset += width {
					chunk := test.input[offset:min(offset+width, len(test.input))]
					if size, err := tail.Write([]byte(chunk)); size != len(chunk) || err != nil {
						t.Fatalf("Write returned %d, %v", size, err)
					}
				}
				if got := tail.finish(); got != test.want {
					t.Fatalf("width %d: got %q, want %q", width, got, test.want)
				}
			}
		})
	}
}
