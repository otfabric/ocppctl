// SPDX-License-Identifier: MIT

package cmd

import (
	"testing"

	"github.com/otfabric/ocppctl/internal/errs"
)

// `server start` with an --allow that is given but names no address (`--allow ""`, an
// empty shell variable; OCPPCTL_ALLOW=,) exits 3 instead of serving. --duration would end
// the server at once if it started.
func TestServerAllowGivenEmpty(t *testing.T) {
	base := []string{"server", "start", "--listen", "127.0.0.1:0", "--insecure-transport", "--no-auth",
		"--control-socket", "", "--duration", "1ms"}
	t.Run("flag", func(t *testing.T) {
		run(t, append(base, "--allow", "")...).want(t, errs.ExitInvalidInput)
	})
	t.Run("env", func(t *testing.T) {
		t.Setenv("OCPPCTL_ALLOW", ",")
		run(t, base...).want(t, errs.ExitInvalidInput)
	})
	t.Run("per source at the total", func(t *testing.T) {
		run(t, append(base, "--max-stations", "4", "--max-stations-per-source", "4")...).want(t, errs.ExitInvalidInput)
	})
	t.Run("given", func(t *testing.T) {
		run(t, append(base, "--allow", "127.0.0.1", "--max-stations", "1", "--max-stations-per-source", "1")...).want(t, errs.ExitOK)
	})
}
