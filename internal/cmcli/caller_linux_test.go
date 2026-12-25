//go:build linux

package cmcli

import "testing"

func TestParseProcStatPPID(t *testing.T) {
	cases := []struct {
		name   string
		stat   string
		want   int
		wantOK bool
	}{
		{
			name:   "simple",
			stat:   "1234 (vibe) S 1000 1234 1234 0 -1 4194304 10 0 0 0",
			want:   1000,
			wantOK: true,
		},
		{
			name:   "comm_with_spaces_and_parens",
			stat:   "9876 (Web Content (v2) worker) R 4321 9876 100 0 -1 0",
			want:   4321,
			wantOK: true,
		},
		{
			name:   "missing_rparen",
			stat:   "1234 (broken S 1000",
			wantOK: false,
		},
		{
			name:   "truncated_after_rparen",
			stat:   "1234 (vibe) S",
			wantOK: false,
		},
		{
			name:   "non_numeric_ppid",
			stat:   "1234 (vibe) S abc 1234",
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseProcStatPPID(tc.stat)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("parseProcStatPPID(%q) = (%d, %v), want (%d, %v)", tc.stat, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestMatchAncestorCaller(t *testing.T) {
	cases := []struct {
		name string
		comm string
		args []string
		want string
	}{
		{
			name: "comm_vibe",
			comm: "vibe",
			args: []string{"/home/user/.local/bin/vibe"},
			want: "vibe",
		},
		{
			name: "comm_vibe_acp",
			comm: "vibe-acp",
			args: []string{"vibe-acp", "--stdio"},
			want: "vibe",
		},
		{
			name: "comm_mistral_vibe",
			comm: "mistral-vibe",
			args: []string{"mistral-vibe"},
			want: "vibe",
		},
		{
			name: "python_vibe_entrypoint",
			comm: "python3",
			args: []string{"/usr/bin/python3", "/home/user/.local/bin/vibe", "--non-interactive"},
			want: "vibe",
		},
		{
			name: "python_with_flag_before_script",
			comm: "python3.12",
			args: []string{"python3.12", "-u", "/home/user/.local/bin/vibe-acp"},
			want: "vibe",
		},
		{
			name: "node_vibe",
			comm: "node",
			args: []string{"node", "/opt/bin/vibe"},
			want: "vibe",
		},
		{
			name: "bash_non_match",
			comm: "bash",
			args: []string{"/bin/bash", "-lc", "cm stats"},
			want: "",
		},
		{
			name: "python_other_script_with_vibe_arg",
			comm: "python3",
			args: []string{"python3", "other.py", "vibe"},
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchAncestorCaller(tc.comm, tc.args); got != tc.want {
				t.Fatalf("matchAncestorCaller(%q, %v) = %q, want %q", tc.comm, tc.args, got, tc.want)
			}
		})
	}
}
