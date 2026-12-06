package engine

import (
	"reflect"
	"testing"
)

func TestDisableConflictingSSSDSockets(t *testing.T) {
	origRunner := sssdSystemctlRunner
	t.Cleanup(func() { sssdSystemctlRunner = origRunner })

	var calls [][]string
	sssdSystemctlRunner = func(args ...string) error {
		cp := make([]string, len(args))
		copy(cp, args)
		calls = append(calls, cp)
		return nil
	}

	disableConflictingSSSDSockets()

	want := [][]string{
		{
			"--no-ask-password", "disable", "--now",
			"sssd-nss.socket", "sssd-pam.socket", "sssd-ssh.socket",
			"sssd-sudo.socket", "sssd-autofs.socket", "sssd-pac.socket",
		},
		{
			"--no-ask-password", "reset-failed",
			"sssd-nss.socket", "sssd-pam.socket", "sssd-ssh.socket",
			"sssd-sudo.socket", "sssd-autofs.socket", "sssd-pac.socket",
		},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("systemctl calls = %#v, want %#v", calls, want)
	}
}
