package microvm

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var (
	pciBDFPattern    = regexp.MustCompile(`^[0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-7]$`)
	sha256HexPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// PCIDevice describes a host PCI device bound to vfio-pci for MicroVM passthrough.
type PCIDevice struct {
	BDF        string `json:"bdf"`
	VendorID   string `json:"vendor_id,omitempty"`
	DeviceID   string `json:"device_id,omitempty"`
	IOMMUGroup int    `json:"iommu_group,omitempty"`
}

func (d PCIDevice) Validate() error {
	if !pciBDFPattern.MatchString(d.BDF) {
		return fmt.Errorf("invalid PCI BDF address %q", d.BDF)
	}
	if d.IOMMUGroup < 0 {
		return errors.New("IOMMU group must be non-negative")
	}
	return nil
}

// TEEKind identifies hardware confidential computing protection for a MicroVM.
type TEEKind string

const (
	TEENone   TEEKind = ""
	TEESEVSNP TEEKind = "sev-snp"
	TEETDX    TEEKind = "tdx"
)

// ConfidentialConfig configures hardware memory encryption and remote attestation.
type ConfidentialConfig struct {
	Kind           TEEKind `json:"kind,omitempty"`
	GuestPolicy    string  `json:"guest_policy,omitempty"`
	AttestationURL string  `json:"attestation_url,omitempty"`
	InitDataSHA256 string  `json:"init_data_sha256,omitempty"`
}

func (c ConfidentialConfig) Validate() error {
	switch c.Kind {
	case TEENone:
		return nil
	case TEESEVSNP, TEETDX:
	default:
		return fmt.Errorf("unsupported TEE kind %q", c.Kind)
	}
	if c.AttestationURL != "" {
		if u, err := url.Parse(c.AttestationURL); err != nil || u.Scheme != "https" || u.Host == "" {
			return errors.New("TEE attestation_url must be HTTPS")
		}
	}
	if c.InitDataSHA256 != "" && !sha256HexPattern.MatchString(strings.ToLower(c.InitDataSHA256)) {
		return errors.New("init_data_sha256 must be a 64-character hex SHA-256 digest")
	}
	return nil
}

// ConfidentialBackend is the extension interface for future VFIO / Confidential MicroVM VMMs.
type ConfidentialBackend interface {
	SupportedTEE() []TEEKind
	Attest(ctx context.Context, sandboxID string) ([]byte, error)
}
