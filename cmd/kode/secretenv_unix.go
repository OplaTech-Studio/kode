//go:build darwin || linux

package main

import (
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

// scrubSecretEnv moves the API keys and other secrets exported in the user's
// shell out of kode's exec-time environment, which commands kode runs could
// otherwise read back (kern.procargs2, /proc/<pid>/environ). The first call
// re-executes kode and does not return; in the re-executed process it puts
// them back into the live environment only (see config.PlanSecretEnv). When
// the re-exec fails kode carries on as it is and /doctor warns.
func scrubSecretEnv() *config.SecretEnvStatus {
	if fd, ok := config.TakeSecretsFD(); ok {
		payload, err := procgroup.ReadInheritedFD(fd, config.MaxSecretPayload)
		if err != nil {
			return &config.SecretEnvStatus{Err: err}
		}
		st := config.RestoreSecretEnv(payload)
		return &st
	}
	plan, err := config.PlanSecretEnv()
	if plan.Count == 0 {
		return &config.SecretEnvStatus{}
	}
	if err == nil {
		err = procgroup.ReexecSelf(plan.Keep, config.SecretsFDEnv, plan.Payload)
	}
	return &config.SecretEnvStatus{Exposed: plan.Count, Err: err}
}
