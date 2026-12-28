package connectors

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/fudomunro/aegis/internal/shared"
)

// Connector-declared data-hygiene seam (issue #433). Follows the Onboarder
// and LocalImportStoreSpec pattern: explicit discovery over the configured
// connector registry, no init(), and no provider literals in core.

var (
	// ErrHygieneReadOnly is returned by ApplyHygiene when a check or
	// connector only supports detection (CanApply == false) and cannot apply
	// approved cleanups upstream.
	ErrHygieneReadOnly = errors.New("hygiene check is read-only")

	// ErrHygieneCheckNotFound is returned when a connector does not declare
	// the requested hygiene check id.
	ErrHygieneCheckNotFound = errors.New("hygiene check not found")
)

// HygieneProvider is an optional interface implemented by connectors that
// declare one or more data-hygiene checks.
//
// DetectHygiene is strictly read-only against the connector's upstream service
// and operates on a single connected service (no cross-service dependency
// required). ApplyHygiene executes an approved cleanup opportunity upstream;
// connectors whose check declares CanApply: false return ErrHygieneReadOnly.
type HygieneProvider interface {
	HygieneChecks() []shared.HygieneCheckSpec
	DetectHygiene(ctx context.Context, checkID string, rules map[string]any) ([]shared.CleanupOpportunity, error)
	ApplyHygiene(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error)
}

// CollectHygieneChecks collects and deterministically sorts every hygiene
// check declared across the configured connector registry. If a connector
// leaves spec.Service empty, its registry key fills it in.
func CollectHygieneChecks(registry map[string]ServiceConnector) []shared.HygieneCheckSpec {
	if len(registry) == 0 {
		return []shared.HygieneCheckSpec{}
	}
	serviceIDs := make([]string, 0, len(registry))
	for id, conn := range registry {
		if conn != nil {
			serviceIDs = append(serviceIDs, id)
		}
	}
	sort.Strings(serviceIDs)

	out := make([]shared.HygieneCheckSpec, 0)
	for _, serviceID := range serviceIDs {
		hp, ok := registry[serviceID].(HygieneProvider)
		if !ok || hp == nil {
			continue
		}
		for _, spec := range hp.HygieneChecks() {
			if strings.TrimSpace(spec.Service) == "" {
				spec.Service = serviceID
			}
			out = append(out, spec)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Service != out[j].Service {
			return out[i].Service < out[j].Service
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// FindHygieneCheck looks up a declared hygiene check by service and check ID
// in registry, returning the normalized spec and its provider.
func FindHygieneCheck(registry map[string]ServiceConnector, service, checkID string) (shared.HygieneCheckSpec, HygieneProvider, bool) {
	service = strings.TrimSpace(service)
	checkID = strings.TrimSpace(checkID)
	if service == "" || checkID == "" || len(registry) == 0 {
		return shared.HygieneCheckSpec{}, nil, false
	}
	conn, ok := registry[service]
	if !ok || conn == nil {
		return shared.HygieneCheckSpec{}, nil, false
	}
	hp, ok := conn.(HygieneProvider)
	if !ok || hp == nil {
		return shared.HygieneCheckSpec{}, nil, false
	}
	for _, spec := range hp.HygieneChecks() {
		if strings.TrimSpace(spec.Service) == "" {
			spec.Service = service
		}
		if spec.ID == checkID {
			return spec, hp, true
		}
	}
	return shared.HygieneCheckSpec{}, nil, false
}

// ValidateHygieneProviderSpecs validates the hygiene check specs declared by
// one connector under serviceID, ensuring each spec is well-formed, scoped to
// serviceID (when specified), and free of duplicate check IDs.
func ValidateHygieneProviderSpecs(serviceID string, specs []shared.HygieneCheckSpec) error {
	serviceID = strings.TrimSpace(serviceID)
	if serviceID == "" {
		return fmt.Errorf("service id is required")
	}
	seen := make(map[string]bool, len(specs))
	for _, spec := range specs {
		if strings.TrimSpace(spec.Service) != "" && spec.Service != serviceID {
			return fmt.Errorf("hygiene check %q declares service %q, expected %q", spec.ID, spec.Service, serviceID)
		}
		if strings.TrimSpace(spec.Service) == "" {
			spec.Service = serviceID
		}
		if err := shared.ValidateHygieneCheckSpec(spec); err != nil {
			return err
		}
		if seen[spec.ID] {
			return fmt.Errorf("duplicate hygiene check id %q for service %q", spec.ID, serviceID)
		}
		seen[spec.ID] = true
	}
	return nil
}
