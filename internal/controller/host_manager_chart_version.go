package controller

import (
	"github.com/Masterminds/semver/v3"
	kdexv1alpha1 "kdex.dev/crds/api/v1alpha1"
)

// MinHostManagerChartVersion is the oldest host-manager chart this operator
// installs: hosts before 0.35.4 lack the /-/check contract
// (kdex-tech/host-manager#310) that the bundled @kdex-tech/ui script library
// (>= 1.3.0) relies on. Prereleases of the floor (0.35.4-rc1) sort below it
// and are refused; build metadata (0.35.4+b1) is ignored.
const MinHostManagerChartVersion = "0.35.4"

// ConditionReasonHostManagerChartUnsupported is the reason on a host whose
// host-manager chart version is below MinHostManagerChartVersion.
const ConditionReasonHostManagerChartUnsupported kdexv1alpha1.ConditionReason = "HostManagerChartUnsupported"

// checkHostManagerChartVersion refuses any explicit pin that is not strict
// semver at or above MinHostManagerChartVersion (ranges and tags such as
// "^0.35" or "latest" included: the floor cannot be verified for them). An
// empty version is accepted: the shipped default leaves it empty and Helm
// resolves the registry's latest chart.
func checkHostManagerChartVersion(version string) error {
	if version == "" {
		return nil
	}
	v, err := semver.StrictNewVersion(version)
	if err != nil {
		return refused(ConditionReasonHostManagerChartUnsupported, "host-manager chart version %s is not an exact semantic version; %s", quoteTenant(version), chartVersionRemedy)
	}
	if v.LessThan(semver.MustParse(MinHostManagerChartVersion)) {
		return refused(ConditionReasonHostManagerChartUnsupported, "host-manager chart version %s is older than the minimum supported %s (prereleases of %s count as older); %s", quoteTenant(version), MinHostManagerChartVersion, MinHostManagerChartVersion, chartVersionRemedy)
	}
	return nil
}

// chartVersionRemedy tells the reader of a refusal how to clear it.
const chartVersionRemedy = "set spec.helm.hostManager.version (or the operator's config.hostDefault.chart.version) to an exact version >= " + MinHostManagerChartVersion + ", or leave it empty for the latest"

// CheckDefaultHostManagerChartVersion reports whether the cluster-wide
// default host-manager chart version would be refused. A refused default
// degrades every host that does not pin its own version, so the operator logs
// it at startup.
func CheckDefaultHostManagerChartVersion(version string) error {
	return checkHostManagerChartVersion(version)
}
