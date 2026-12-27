package branchdam

import "slices"

// Server capabilities this client gates a request on (branchDAM
// docs/agent-api.md "Version negotiation"). Names are append-only; the
// others the server lists have no client-side gate.
const (
	CapabilityTusUpload       = "tusUpload"
	CapabilityCatalogSnapshot = "catalogSnapshot"
	CapabilityCheckContent    = "checkContent"
	CapabilityImports         = "imports"
	// CapabilityResolveClipMatching gates request fields an older server
	// rejects, so it is checked with HasCapability, not lacksCapability.
	CapabilityResolveClipMatching = "resolveClipMatching"
	// CapabilityResolveRenders gates the snapshot's renders, likewise with
	// HasCapability.
	CapabilityResolveRenders = "resolveRenders"
)

// negotiation is what the last successful handshake said about the server.
type negotiation struct {
	capabilities     []string
	minClientVersion string
}

func (c *Client) noteHandshake(hs *HandshakeResponse) {
	c.negotiated.Store(&negotiation{
		capabilities:     slices.Clone(hs.Capabilities),
		minClientVersion: hs.MinClientVersion,
	})
}

// lacksCapability reports that the server listed its capabilities and name
// is not among them. It is false before a handshake and for an empty list (a
// server older than the field), so the caller then asks the server.
func (c *Client) lacksCapability(name string) bool {
	n := c.negotiated.Load()
	return n != nil && len(n.capabilities) > 0 && !slices.Contains(n.capabilities, name)
}

// HasCapability reports that the last successful handshake listed name. It is
// false before one and for a server that lists nothing.
func (c *Client) HasCapability(name string) bool {
	n := c.negotiated.Load()
	return n != nil && slices.Contains(n.capabilities, name)
}

// MinClientVersion is the minClientVersion of the last successful handshake:
// "" before one, or when the server sets none.
func (c *Client) MinClientVersion() string {
	if n := c.negotiated.Load(); n != nil {
		return n.minClientVersion
	}
	return ""
}
