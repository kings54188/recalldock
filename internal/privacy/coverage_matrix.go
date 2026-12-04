package privacy

type ControlCapability string

const (
	CapObserve      ControlCapability = "OBSERVE"
	CapDeny         ControlCapability = "DENY"
	CapNotSupported ControlCapability = "NOT_SUPPORTED"
)

type EvidenceGrade string

const (
	EvidenceEndToEndCounterfactual EvidenceGrade = "COUNTERFACTUAL_VERIFIED"
	EvidenceArchitecturalBoundary  EvidenceGrade = "ARCHITECTURAL_BOUNDARY"
)

type CoverageRow struct {
	Host          string              `json:"host"`
	HostVersion   string              `json:"host_version"`
	Surface       string              `json:"surface"`
	Capabilities  []ControlCapability `json:"capabilities"`
	Evidence      EvidenceGrade       `json:"evidence"`
	BoundaryNotes string              `json:"boundary_notes"`
}

func VerifiedHostCoverageMatrix() []CoverageRow {
	return []CoverageRow{
		{"recalldock_gateway", "guards-v2", "gateway_tool_args_and_results", []ControlCapability{CapObserve, CapDeny}, EvidenceEndToEndCounterfactual, "Warn audits strong credential findings locally. Strict rejects observed credentials and protected path arguments. Allowed payloads pass unchanged."},
		{"dsh", "0.2.2-rc.5", "native_tools_and_model", []ControlCapability{CapNotSupported}, EvidenceArchitecturalBoundary, "Compatibility plugin registers no native tool hooks."},
		{"antigravity", "", "native_tools_and_model", []ControlCapability{CapNotSupported}, EvidenceArchitecturalBoundary, "Candidate plugin uses session registration and Gateway only."},
		{"claude-code", "", "native_tools_and_model", []ControlCapability{CapNotSupported}, EvidenceArchitecturalBoundary, "Candidate plugin uses session registration and Gateway only."},
		{"codex", "", "native_tools_and_model", []ControlCapability{CapNotSupported}, EvidenceArchitecturalBoundary, "Candidate plugin uses session registration and Gateway only."},
	}
}
