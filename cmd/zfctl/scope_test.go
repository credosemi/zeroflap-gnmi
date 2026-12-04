package main

import (
	"strings"
	"testing"
)

func TestLinkScopeResolve(t *testing.T) {
	cases := []struct {
		name         string
		in           linkScope
		target, side string
		wantErr      string
	}{
		{name: "nothing", in: linkScope{}},
		{name: "explicit", in: linkScope{target: "Remote", side: "MEDIA"}, target: "remote", side: "media"},
		{name: "shorthands", in: linkScope{local: true, host: true}, target: "local", side: "host"},
		{name: "shorthand agrees with explicit", in: linkScope{target: "remote", remote: true}, target: "remote"},
		{name: "shorthand conflicts with explicit", in: linkScope{target: "remote", local: true}, wantErr: "--local conflicts with --target remote"},
		{name: "both target shorthands", in: linkScope{local: true, remote: true}, wantErr: "--remote conflicts with --target local"},
		{name: "both side shorthands", in: linkScope{host: true, media: true}, wantErr: "--media conflicts with --side host"},
		{name: "bad target", in: linkScope{target: "far"}, wantErr: `invalid --target "far" (valid: local, remote)`},
		{name: "bad side", in: linkScope{side: "line"}, wantErr: `invalid --side "line" (valid: host, media)`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target, side, err := tc.in.resolve()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if target != tc.target || side != tc.side {
				t.Errorf("resolve() = (%q, %q), want (%q, %q)", target, side, tc.target, tc.side)
			}
		})
	}
}

func TestExpandIfaces(t *testing.T) {
	cases := []struct {
		in, want, wantErr string
	}{
		{in: "swp1", want: "swp1"},
		{in: "swp1,swp2", want: "swp1,swp2"},
		{in: "swp1-3", want: "swp1,swp2,swp3"},
		{in: "swp1-swp3", want: "swp1,swp2,swp3"},
		{in: "swp1-3,12", want: "swp1,swp2,swp3,swp12"},
		{in: "swp1-3,swp12", want: "swp1,swp2,swp3,swp12"},
		{in: "swp1-3,10-11", want: "swp1,swp2,swp3,swp10,swp11"},
		{in: "swp7,9", want: "swp7,swp9"},
		{in: "swp2,swp1-3", want: "swp2,swp1,swp3"}, // order kept, duplicates dropped
		{in: "Ethernet5/1-3", want: "Ethernet5/1,Ethernet5/2,Ethernet5/3"},
		{in: " swp1 , swp2 ", want: "swp1,swp2"},
		{in: "eth,lo", want: "eth,lo"}, // no trailing number: passed through
		{in: "swp1-swp3,Ethernet4-6", want: "swp1,swp2,swp3,Ethernet4,Ethernet5,Ethernet6"},
		{in: "12", wantErr: "bare number needs a named interface"},
		{in: "1-3", wantErr: "bare range needs a named interface"},
		{in: "swp3-1", wantErr: "end is before start"},
		{in: "swp1-Ethernet3", wantErr: "ends differ"},
		{in: "swp1-x", wantErr: "must end in a number"},
		{in: "swp1-99999", wantErr: "more than 4096"},
	}
	for _, tc := range cases {
		got, err := expandIfaces(tc.in)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("expandIfaces(%q) err = %v, want %q", tc.in, err, tc.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("expandIfaces(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("expandIfaces(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
