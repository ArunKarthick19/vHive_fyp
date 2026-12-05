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
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	log "github.com/sirupsen/logrus"
)

// Outbound networking for the standalone Firecracker VMs. Each guest sits
// behind its own tap fcweb<n> in 10.200.0.0/16 and routes via the host, so
// the host must forward its packets and masquerade them, as a CNI does for
// pods. Without it a guest reaches only its host end and cannot reach the
// internet or cluster services (CoreDNS included).
//
// The rules are idempotent (each is checked before it is added) and are
// deliberately never removed at shutdown: they only match fcweb* traffic,
// they are harmless without VMs, and a restarted shim finds them in place.
const (
	fcwebSubnet    = "10.200.0.0/16"
	fcwebTapPrefix = "fcweb+" // iptables wildcard for every fcweb<n> tap
)

// ipForwardPath is the sysctl net.ipv4.ip_forward.
var ipForwardPath = "/proc/sys/net/ipv4/ip_forward"

// iptablesRule is one rule: table, chain and match/target.
type iptablesRule struct {
	table, chain string
	spec         []string
	// insert puts the rule first in its chain (-I) rather than last (-A):
	// a FORWARD ACCEPT must come before any DROP another component appends.
	insert bool
}

func (r iptablesRule) args(op string) []string {
	return append([]string{"-t", r.table, op, r.chain}, r.spec...)
}

// addOp is how a missing rule is added: -I (first) or -A (last).
func (r iptablesRule) addOp() string {
	if r.insert {
		return "-I"
	}
	return "-A"
}

// String is the command that adds r, as it is logged.
func (r iptablesRule) String() string { return strings.Join(r.args(r.addOp()), " ") }

// fcwebRules are the rules the VMs need:
//   - masquerade guest traffic leaving through anything but an fcweb tap;
//   - accept forwarding from and to the taps, for nodes whose FORWARD
//     policy is not ACCEPT.
func fcwebRules() []iptablesRule {
	return []iptablesRule{
		{table: "nat", chain: "POSTROUTING", spec: []string{"-s", fcwebSubnet, "!", "-o", fcwebTapPrefix, "-j", "MASQUERADE"}},
		{table: "filter", chain: "FORWARD", spec: []string{"-i", fcwebTapPrefix, "-j", "ACCEPT"}, insert: true},
		{table: "filter", chain: "FORWARD", spec: []string{"-o", fcwebTapPrefix, "-j", "ACCEPT"}, insert: true},
	}
}

// commandRunner runs a command and returns its combined output; err is
// non-nil if it could not run or exited non-zero.
type commandRunner func(name string, args ...string) ([]byte, error)

func execRunner(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

// ensureIptablesRules adds each rule that `iptables -C` does not find. It
// never flushes or deletes anything, so rules of other components and a
// matching rule added by hand are left as they are, and nothing is
// duplicated. It returns the rules it added.
func ensureIptablesRules(run commandRunner, rules []iptablesRule) ([]iptablesRule, error) {
	var added []iptablesRule
	var errs []error
	for _, r := range rules {
		if _, err := run("iptables", r.args("-C")...); err == nil {
			continue // already there
		}
		op := r.addOp()
		if out, err := run("iptables", r.args(op)...); err != nil {
			errs = append(errs, fmt.Errorf("iptables %s: %w: %s", strings.Join(r.args(op), " "), err, bytes.TrimSpace(out)))
			continue
		}
		added = append(added, r)
	}
	return added, errors.Join(errs...)
}

// ensureIPForward turns on net.ipv4.ip_forward if it is off, and reports
// whether it had to.
func ensureIPForward(path string) (bool, error) {
	cur, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(cur)) == "1" {
		return false, nil
	}
	if err := os.WriteFile(path, []byte("1\n"), 0o644); err != nil {
		return false, fmt.Errorf("enabling ip_forward: %w", err)
	}
	return true, nil
}

// ensureHostNet sets up the host for the VMs' outbound traffic. A failure
// is only logged: VMs still boot and serve requests through queue-proxy,
// they just cannot reach out.
func ensureHostNet(run commandRunner) {
	if changed, err := ensureIPForward(ipForwardPath); err != nil {
		log.WithError(err).Warn("Firecracker VMs: cannot ensure net.ipv4.ip_forward=1; guests may have no outbound network")
	} else if changed {
		log.Info("Firecracker VMs: enabled net.ipv4.ip_forward")
	}
	added, err := ensureIptablesRules(run, fcwebRules())
	for _, r := range added {
		log.WithField("rule", r.String()).Info("Firecracker VMs: added iptables rule")
	}
	if err != nil {
		log.WithError(err).Warn("Firecracker VMs: cannot ensure iptables rules; guests may have no outbound network")
	}
}
