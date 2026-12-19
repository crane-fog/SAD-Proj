package recon

import (
	"context"

	"simple-ops/internal/openapi"
)

// ValidateManifest validates manifest metadata and YAML rules before saving.
func (s *Service) ValidateManifest(ctx context.Context, _ string, r openapi.ValidateManifestRequest) (any, error) {
	return s.ValidateManifestSpec(ctx, r)
}

// SaveDraft creates a new Draft manifest or saves a new version of a Draft or Suspended manifest.
func (s *Service) SaveDraft(ctx context.Context, actor string, r openapi.SaveDraftRequest) (any, error) {
	return s.SaveManifestDraft(ctx, actor, r)
}

// DryRun executes an immediate read-only probe against a saved Draft manifest version.
func (s *Service) DryRun(ctx context.Context, actor string, r openapi.DryRunRequest) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	manifestID, err := s.EnsureManifestDryRunTarget(ctx, r)
	if err != nil {
		return nil, err
	}
	report, err := s.Probe(ctx, manifestID, r.Version, "DryRun")
	if err != nil {
		return nil, err
	}
	if report.Observations == nil {
		report.Observations = make([]openapi.RuleObservation, 0)
	}
	s.RecordManifestDryRunAudit(ctx, actor, manifestID, r.Version, report)
	return report, nil
}

// Activate idempotently activates a Draft manifest with a valid DryRun report and enqueues scheduling.
func (s *Service) Activate(ctx context.Context, actor string, r openapi.ActivateManifestRequest) (any, error) {
	return s.ActivateManifestVersion(ctx, actor, r)
}

// ListManifests returns non-deleted manifest summaries, optionally filtered by node_id.
func (s *Service) ListManifests(ctx context.Context, nodeID string) (any, error) {
	items, err := s.ListManifestSummaries(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": items}, nil
}

// ManifestDetail returns the current version content and schedule state of a manifest.
func (s *Service) ManifestDetail(ctx context.Context, id string) (any, error) {
	return s.GetManifestDetail(ctx, id)
}

// DryRunResult returns a persisted DryRun probe report by probe_id.
func (s *Service) DryRunResult(ctx context.Context, id string) (any, error) {
	return s.GetManifestDryRunReport(ctx, id)
}

// Activation queries the latest activation and schedule status by activation request_id.
func (s *Service) Activation(ctx context.Context, requestID string) (any, error) {
	return s.GetManifestActivation(ctx, requestID)
}
