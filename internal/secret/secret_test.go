package secret

import "testing"

func TestFlagAndEnvAssign(t *testing.T) {
	for a, want := range map[string]bool{
		"--password": true, "-token": true, "--api-key": true, "--DB_PASS": true,
		"--password=x": false, "--verbose": false, "password": false, "--": false,
	} {
		if Flag(a) != want {
			t.Errorf("Flag(%q) = %v", a, !want)
		}
	}
	for a, want := range map[string]bool{
		"PGPASSWORD=x": true, "GITHUB_TOKEN=": true, "LANG=C": false, "pgpassword=x": false, "PGPASSWORD": false,
	} {
		if EnvAssign(a) != want {
			t.Errorf("EnvAssign(%q) = %v", a, !want)
		}
	}
}

// ValueFlag: only flags that take a secret as their value, always a subset
// of Flag.
func TestValueFlag(t *testing.T) {
	for a, want := range map[string]bool{
		"--password": true, "-token": true, "--api-key": true, "--apikey": true, "--DB_PASS": true,
		"--pass": true, "-passin": true, "--authToken": true, "--auth": true, "--auth-type": true,
		"--client-secret": true, "--oauth2-bearer": true, "--session-id": true, "--dbPassword": true,
		"--dangerously-bypass-approvals-and-sandbox": false, "--passWithNoTests": false,
		"--anyauth": false, "--author": false, "--oauth": false, "--no-password": false,
		"--password-stdin": false, "--ask-pass": false, "--ask-become-pass": false,
		"--max-tokens": false, "--tokenizer": false, "--password=x": false, "--verbose": false, "--": false,
	} {
		if ValueFlag(a) != want {
			t.Errorf("ValueFlag(%q) = %v", a, !want)
		}
		if ValueFlag(a) && !Flag(a) {
			t.Errorf("ValueFlag(%q) but not Flag", a)
		}
	}
}
