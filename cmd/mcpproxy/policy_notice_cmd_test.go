package main

import "testing"

func TestPolicyNoticesCmdShape(t *testing.T) {
	cmd := newPolicyNoticesCmd()
	if cmd.Use != "notices" {
		t.Fatalf("use %q", cmd.Use)
	}
	sub, _, err := cmd.Find([]string{"dismiss"})
	if err != nil || sub == nil || sub.Name() != "dismiss" {
		t.Fatalf("dismiss subcommand missing: %v", err)
	}
	if err := sub.Args(sub, []string{}); err == nil {
		t.Fatal("dismiss needs an id")
	}
	if err := sub.Args(sub, []string{"policy_migration"}); err != nil {
		t.Fatal(err)
	}
}
