// MIT License
//
// Copyright (c) 2023 Georgiy Lebedev, Plamen Petrov, Nathaniel Tornow and vHive team
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

package firecracker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// fakeIptables keeps rules as "table chain spec" lines and answers -C, -A
// and -I like iptables; failAdd makes every add fail.
type fakeIptables struct {
	rules   []string
	calls   []string
	failAdd bool
}

func (f *fakeIptables) run(name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	if name != "iptables" || len(args) < 4 || args[0] != "-t" {
		return nil, errors.New("unexpected command")
	}
	key := args[1] + " " + args[3] + " " + strings.Join(args[4:], " ")
	switch args[2] {
	case "-C":
		for _, r := range f.rules {
			if r == key {
				return nil, nil
			}
		}
		return []byte("Bad rule (does a matching rule exist in that chain?)."), errors.New("exit status 1")
	case "-A", "-I":
		if f.failAdd {
			return []byte("Permission denied (you must be root)"), errors.New("exit status 4")
		}
		if args[2] == "-I" {
			f.rules = append([]string{key}, f.rules...)
		} else {
			f.rules = append(f.rules, key)
		}
		return nil, nil
	}
	return nil, errors.New("unexpected op " + args[2])
}

const manualMasq = "nat POSTROUTING -s 10.200.0.0/16 ! -o fcweb+ -j MASQUERADE"

func TestEnsureIptablesRulesAddsMissingOnce(t *testing.T) {
	f := &fakeIptables{rules: []string{"filter FORWARD -j KUBE-FORWARD"}}
	added, err := ensureIptablesRules(f.run, fcwebRules())
	require.NoError(t, err)
	require.Len(t, added, 3)
	require.Equal(t, []string{
		"filter FORWARD -o fcweb+ -j ACCEPT", // inserted, so ahead of other rules
		"filter FORWARD -i fcweb+ -j ACCEPT",
		"filter FORWARD -j KUBE-FORWARD",
		manualMasq, // appended
	}, f.rules)
	require.Contains(t, f.calls, "iptables -t nat -A POSTROUTING -s 10.200.0.0/16 ! -o fcweb+ -j MASQUERADE")
	require.Contains(t, f.calls, "iptables -t filter -I FORWARD -i fcweb+ -j ACCEPT")
	require.Equal(t, "-t filter -I FORWARD -i fcweb+ -j ACCEPT", added[1].String(), "logged as it was added")

	// A second run (shim restart) finds everything and adds nothing.
	before := append([]string(nil), f.rules...)
	f.calls = nil
	added, err = ensureIptablesRules(f.run, fcwebRules())
	require.NoError(t, err)
	require.Empty(t, added)
	require.Equal(t, before, f.rules)
	for _, c := range f.calls {
		require.Contains(t, c, " -C ", "only checks on the second run")
	}
}

func TestEnsureIptablesRulesKeepsAManualRule(t *testing.T) {
	f := &fakeIptables{rules: []string{manualMasq}}
	added, err := ensureIptablesRules(f.run, fcwebRules())
	require.NoError(t, err)
	require.Len(t, added, 2, "only the FORWARD rules")
	n := 0
	for _, r := range f.rules {
		if r == manualMasq {
			n++
		}
	}
	require.Equal(t, 1, n, "the existing MASQUERADE is not duplicated")
}

func TestEnsureIptablesRulesReportsFailures(t *testing.T) {
	f := &fakeIptables{failAdd: true}
	added, err := ensureIptablesRules(f.run, fcwebRules())
	require.Empty(t, added)
	require.ErrorContains(t, err, "MASQUERADE")
	require.ErrorContains(t, err, "Permission denied")
	require.Len(t, f.calls, 6, "every rule is still tried after one fails")

	// ensureHostNet only logs it.
	ipForwardPath = filepath.Join(t.TempDir(), "missing")
	t.Cleanup(func() { ipForwardPath = "/proc/sys/net/ipv4/ip_forward" })
	ensureHostNet(f.run)
}

func TestEnsureIPForward(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ip_forward")
	require.NoError(t, os.WriteFile(p, []byte("0\n"), 0o644))
	changed, err := ensureIPForward(p)
	require.NoError(t, err)
	require.True(t, changed)
	got, _ := os.ReadFile(p)
	require.Equal(t, "1", strings.TrimSpace(string(got)))

	changed, err = ensureIPForward(p)
	require.NoError(t, err)
	require.False(t, changed, "already on: not written again")

	_, err = ensureIPForward(filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)
}
