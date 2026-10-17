package harp

const (
	ServiceProtocolVersion  uint32 = 1
	CapabilityLeases               = "leases-v1"
	CapabilityEndpointState        = "endpoint-state-v1"
	CapabilityBalancing            = "balancing-v1"
)

// ServiceCapabilities returns a fresh slice so callers can safely customize it.
func ServiceCapabilities() []string {
	return []string{CapabilityLeases, CapabilityEndpointState, CapabilityBalancing}
}
