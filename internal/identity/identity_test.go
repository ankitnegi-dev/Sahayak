package identity

import "testing"

func TestCanonicalPhone(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "webhook digits", in: "919812345678", want: "+919812345678"},
		{name: "already e164", in: "+919812345678", want: "+919812345678"},
		{name: "whitespace", in: "  +919812345678 ", want: "+919812345678"},
		{name: "short digits", in: "12345", want: "+12345"},
		{name: "letters unchanged", in: "not-a-phone", want: "not-a-phone"},
		{name: "empty", in: "   ", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CanonicalPhone(tc.in); got != tc.want {
				t.Errorf("CanonicalPhone(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
