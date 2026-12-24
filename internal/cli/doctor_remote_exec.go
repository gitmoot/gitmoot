package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/doctor"
)

const remoteExecDoctorCheckName = "remote exec config"

func remoteExecDoctorCheck(paths config.Paths) (doctor.Check, bool) {
	cfg, err := config.LoadRemoteExecConfig(paths)
	if err == nil {
		detail := fmt.Sprintf("[remote_exec] configuration valid (backend %s)", cfg.Backend)
		// Each declared sandboxd provider's OMP upload is checked here, so a
		// missing or wrong-architecture binary shows up before a review needs it.
		for _, provider := range config.RemoteExecSandboxdProviders() {
			if cfg.SandboxdProviders[provider] == nil {
				continue
			}
			view, err := cfg.ForProvider(provider)
			if err == nil {
				err = view.ValidateOMPExecutable()
			}
			if err != nil {
				return doctor.Check{
					Name:     remoteExecDoctorCheckName,
					Required: true,
					Detail:   fmt.Sprintf("invalid [remote_exec] configuration: %v", err),
				}, true
			}
			if view.OMPLinuxFile != "" {
				detail += fmt.Sprintf("; provider %s uploads linux/%s omp %s", provider, view.OMPGuestArch, view.OMPLinuxFile)
			} else {
				detail += fmt.Sprintf("; provider %s declared without an omp executable", provider)
			}
		}
		// A declared AnySandbox provider is preflighted the way a request for
		// it is (key file included), and a cap that admits nothing is named
		// here rather than at the first refused provision.
		if cfg.AnySandbox != nil {
			provider := config.RemoteExecProviderAnySandbox
			if err := cfg.ValidateProvider(provider); err != nil {
				return doctor.Check{
					Name:     remoteExecDoctorCheckName,
					Required: true,
					Detail:   fmt.Sprintf("invalid [remote_exec] configuration: %v", err),
				}, true
			}
			view, _ := cfg.ForProvider(provider)
			if admits, reason := view.ExecBackendCost.Admits(); admits {
				detail += fmt.Sprintf("; provider %s at %s (domain %s)", provider, config.RedactedEndpoint(view.E2BBaseURL), view.E2BDomain)
			} else {
				detail += fmt.Sprintf("; provider %s admits no provision (%s cost keys): %s", provider, config.AnySandboxProviderSection(), reason)
			}
		}
		return doctor.Check{
			Name:     remoteExecDoctorCheckName,
			OK:       true,
			Required: true,
			Detail:   detail,
		}, true
	}
	if errors.Is(err, os.ErrNotExist) {
		return doctor.Check{
			Name:     remoteExecDoctorCheckName,
			OK:       true,
			Required: true,
			Detail:   "[remote_exec] not configured; local backend defaults apply",
		}, true
	}
	return doctor.Check{
		Name:     remoteExecDoctorCheckName,
		Required: true,
		Detail:   fmt.Sprintf("invalid [remote_exec] configuration: %v", err),
	}, true
}

const remoteExecCostDoctorCheckName = "remote exec cost"

// remoteExecCostWarningDoctorCheck warns when cost_per_hour_usd is set and
// cost_per_attempt_usd is below (job_timeout_max + runtimeLeaseTeardownGrace)
// * cost_per_hour_usd (#2144). This is a non-blocking warning so operators can
// still lower limits on purpose to hold reviews.
func remoteExecCostWarningDoctorCheck(paths config.Paths) (doctor.Check, bool) {
	cfg, err := config.LoadRemoteExecConfig(paths)
	if err != nil {
		return doctor.Check{}, false
	}
	daemonCfg, err := config.LoadDaemonRuntimeConfig(paths)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return doctor.Check{}, false
	}
	_, jobTimeoutMax := daemonCfg.JobTimeoutPolicy()
	maxLifetime := jobTimeoutMax + runtimeLeaseTeardownGrace

	var warnings []string
	if msg, short := cfg.ExecBackendCost.AttemptReservationShortfall(maxLifetime); short {
		warnings = append(warnings, msg)
	}
	if cfg.AnySandbox != nil {
		if msg, short := cfg.AnySandbox.Cost.AttemptReservationShortfall(maxLifetime); short {
			warnings = append(warnings, msg)
		}
	}
	if len(warnings) == 0 {
		return doctor.Check{}, false
	}
	return doctor.Check{
		Name:     remoteExecCostDoctorCheckName,
		Required: false,
		Detail:   strings.Join(warnings, "; "),
	}, true
}
