// Package version exposes build and schema identifiers used across MacPowerLab.
package version

const (
	Version               = "1.5.0"
	MinimumMacOS          = "14.0"
	Commit                = "benchmark-completion-manifest"
	PowerSampleSchema     = "macpowerlab.power_sample.v1"
	AppPowerSchema        = "macpowerlab.app_power.v1"
	EventSchema           = "macpowerlab.event.v1"
	TestRunSchema         = "macpowerlab.test_run.v1"
	SessionSchema         = "macpowerlab.session.v1"
	StatusSchema          = "macpowerlab.status.v1"
	SummarySchema         = "macpowerlab.session_summary.v1"
	ReportArtifactSchema  = "macpowerlab.report_artifact.v1"
	ParitySchema          = "macpowerlab.parity_report.v1"
	RuntimeSettingsSchema = "macpowerlab.runtime_settings.v1"
)
