package admin

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	pbflagsv1 "github.com/SpotlightGOV/pbflags/gen/pbflags/v1"
	"github.com/SpotlightGOV/pbflags/internal/authn"
)

// AdminService implements the FlagAdminService Connect handler.
type AdminService struct {
	store                 *Store
	logger                *slog.Logger
	allowRuntimeOverrides bool
}

// AdminServiceOption configures optional AdminService behavior.
type AdminServiceOption func(*AdminService)

// WithAllowRuntimeOverrides enables every state-changing RPC: condition
// overrides, sync lock acquire/release, flag state updates (kill/unkill),
// and launch ramp/status/kill/unkill. Default is disabled — operators
// opt in via the --allow-runtime-overrides server flag (default true at
// the binary level; off only on locked-down read-only deployments).
func WithAllowRuntimeOverrides() AdminServiceOption {
	return func(a *AdminService) { a.allowRuntimeOverrides = true }
}

// NewAdminService creates a FlagAdminService handler.
func NewAdminService(store *Store, logger *slog.Logger, opts ...AdminServiceOption) *AdminService {
	a := &AdminService{store: store, logger: logger}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

func (a *AdminService) ListFeatures(ctx context.Context, _ *pbflagsv1.ListFeaturesRequest) (*pbflagsv1.ListFeaturesResponse, error) {
	features, _, err := a.store.ListFeatures(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	return &pbflagsv1.ListFeaturesResponse{Features: features}, nil
}

func (a *AdminService) GetFlag(ctx context.Context, req *pbflagsv1.GetFlagRequest) (*pbflagsv1.GetFlagResponse, error) {
	flagID := req.FlagId
	if flagID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "")
	}

	flag, _, err := a.store.GetFlag(ctx, flagID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	if flag == nil {
		return nil, connect.NewError(connect.CodeNotFound, "")
	}
	return &pbflagsv1.GetFlagResponse{Flag: flag}, nil
}

func (a *AdminService) UpdateFlagState(ctx context.Context, req *pbflagsv1.UpdateFlagStateRequest) (*pbflagsv1.UpdateFlagStateResponse, error) {
	if !a.allowRuntimeOverrides {
		return nil, errRuntimeOverridesDisabled()
	}
	if req.FlagId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "")
	}
	if req.State == pbflagsv1.State_STATE_UNSPECIFIED {
		return nil, connect.NewError(connect.CodeInvalidArgument, "")
	}

	// Prefer authenticated identity; fall back to request-level actor field.
	actor := authn.SubjectFromContext(ctx, req.Actor)

	a.logger.Info("updating flag state",
		"flag_id", req.FlagId, "state", req.State.String(), "actor", actor)

	if err := a.store.UpdateFlagState(ctx, req.FlagId, req.State, actor); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	return &pbflagsv1.UpdateFlagStateResponse{}, nil
}

func (a *AdminService) SetFlagOverride(_ context.Context, _ *pbflagsv1.SetFlagOverrideRequest) (*pbflagsv1.SetFlagOverrideResponse, error) {
	return nil, connect.Errorf(connect.CodeUnimplemented, "per-entity overrides have been removed; use conditions instead")
}

func (a *AdminService) RemoveFlagOverride(_ context.Context, _ *pbflagsv1.RemoveFlagOverrideRequest) (*pbflagsv1.RemoveFlagOverrideResponse, error) {
	return nil, connect.Errorf(connect.CodeUnimplemented, "per-entity overrides have been removed; use conditions instead")
}

func (a *AdminService) GetAuditLog(ctx context.Context, req *pbflagsv1.GetAuditLogRequest) (*pbflagsv1.GetAuditLogResponse, error) {
	entries, err := a.store.GetAuditLog(ctx, AuditLogFilter{FlagID: req.FlagId, Limit: req.Limit})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	return &pbflagsv1.GetAuditLogResponse{Entries: entries}, nil
}

// ── Launch RPCs ─────────────────────────────────────────────────────

func (a *AdminService) ListLaunches(ctx context.Context, req *pbflagsv1.ListLaunchesRequest) (*pbflagsv1.ListLaunchesResponse, error) {
	var launches []Launch
	var err error
	if fid := req.GetFeatureId(); fid != "" {
		launches, err = a.store.ListLaunchesAffecting(ctx, fid)
	} else {
		launches, err = a.store.ListAllLaunches(ctx)
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	return &pbflagsv1.ListLaunchesResponse{
		Launches: launchesToProto(launches),
	}, nil
}

func (a *AdminService) GetLaunch(ctx context.Context, req *pbflagsv1.GetLaunchRequest) (*pbflagsv1.GetLaunchResponse, error) {
	if req.GetLaunchId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "")
	}
	l, err := a.store.GetLaunch(ctx, req.GetLaunchId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	if l == nil {
		return nil, connect.NewError(connect.CodeNotFound, "")
	}
	return &pbflagsv1.GetLaunchResponse{
		Launch: launchToProto(l),
	}, nil
}

func (a *AdminService) UpdateLaunchRamp(ctx context.Context, req *pbflagsv1.UpdateLaunchRampRequest) (*pbflagsv1.UpdateLaunchRampResponse, error) {
	if !a.allowRuntimeOverrides {
		return nil, errRuntimeOverridesDisabled()
	}
	if req.GetLaunchId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "")
	}
	source := req.GetSource()
	if source == "" {
		source = "cli" // default for API callers
	}
	actor := authn.SubjectFromContext(ctx, "api")
	a.logger.Info("updating launch ramp",
		"launch_id", req.GetLaunchId(), "ramp_pct", req.GetRampPercentage(), "source", source, "actor", actor)
	prevSource, err := a.store.UpdateLaunchRamp(ctx, req.GetLaunchId(), int(req.GetRampPercentage()), source, actor)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	resp := &pbflagsv1.UpdateLaunchRampResponse{}
	if prevSource == "config" {
		resp.Warning = "ramp_percentage is defined in config; this change will be overwritten on next sync"
	}
	return resp, nil
}

// validLaunchStatuses is the set of allowed launch lifecycle statuses,
// matching the DB CHECK constraint.
var validLaunchStatuses = map[string]bool{
	"CREATED": true, "ACTIVE": true, "SOAKING": true,
	"COMPLETED": true, "ABANDONED": true,
}

func (a *AdminService) UpdateLaunchStatus(ctx context.Context, req *pbflagsv1.UpdateLaunchStatusRequest) (*pbflagsv1.UpdateLaunchStatusResponse, error) {
	if !a.allowRuntimeOverrides {
		return nil, errRuntimeOverridesDisabled()
	}
	if req.GetLaunchId() == "" || req.GetStatus() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "")
	}
	if !validLaunchStatuses[req.GetStatus()] {
		return nil, connect.Errorf(connect.CodeInvalidArgument,
			"invalid status %q; must be one of CREATED, ACTIVE, SOAKING, COMPLETED, ABANDONED", req.GetStatus())
	}
	actor := authn.SubjectFromContext(ctx, "api")
	a.logger.Info("updating launch status",
		"launch_id", req.GetLaunchId(), "status", req.GetStatus(), "actor", actor)
	if err := a.store.UpdateLaunchStatus(ctx, req.GetLaunchId(), req.GetStatus(), actor); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	return &pbflagsv1.UpdateLaunchStatusResponse{}, nil
}

func (a *AdminService) KillLaunch(ctx context.Context, req *pbflagsv1.KillLaunchRequest) (*pbflagsv1.KillLaunchResponse, error) {
	if !a.allowRuntimeOverrides {
		return nil, errRuntimeOverridesDisabled()
	}
	if req.GetLaunchId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "")
	}
	actor := authn.SubjectFromContext(ctx, "api")
	a.logger.Info("killing launch", "launch_id", req.GetLaunchId(), "actor", actor)
	if err := a.store.KillLaunch(ctx, req.GetLaunchId(), actor); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	return &pbflagsv1.KillLaunchResponse{}, nil
}

func (a *AdminService) UnkillLaunch(ctx context.Context, req *pbflagsv1.UnkillLaunchRequest) (*pbflagsv1.UnkillLaunchResponse, error) {
	if !a.allowRuntimeOverrides {
		return nil, errRuntimeOverridesDisabled()
	}
	if req.GetLaunchId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "")
	}
	actor := authn.SubjectFromContext(ctx, "api")
	a.logger.Info("unkilling launch", "launch_id", req.GetLaunchId(), "actor", actor)
	if err := a.store.UnkillLaunch(ctx, req.GetLaunchId(), actor); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	return &pbflagsv1.UnkillLaunchResponse{}, nil
}

// ── Sync lock RPCs ──────────────────────────────────────────────────

func (a *AdminService) AcquireSyncLock(ctx context.Context, req *pbflagsv1.AcquireSyncLockRequest) (*pbflagsv1.AcquireSyncLockResponse, error) {
	if !a.allowRuntimeOverrides {
		return nil, errRuntimeOverridesDisabled()
	}
	if req.GetReason() == "" {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "reason is required")
	}
	actor := authn.SubjectFromContext(ctx, "")
	a.logger.Info("acquiring sync lock", "actor", actor, "reason", req.GetReason())
	info, err := a.store.AcquireSyncLock(ctx, actor, req.GetReason())
	if err != nil {
		var held *SyncLockHeldError
		if errors.As(err, &held) {
			return nil, connect.Errorf(connect.CodeFailedPrecondition,
				"sync is already locked by %s since %s: %s",
				held.Info.Actor, held.Info.CreatedAt.Format(time.RFC3339), held.Info.Reason)
		}
		return nil, mapStoreErr(err)
	}
	return &pbflagsv1.AcquireSyncLockResponse{
		HeldSince: timestamppb.New(info.CreatedAt),
	}, nil
}

func (a *AdminService) ReleaseSyncLock(ctx context.Context, req *pbflagsv1.ReleaseSyncLockRequest) (*pbflagsv1.ReleaseSyncLockResponse, error) {
	if !a.allowRuntimeOverrides {
		return nil, errRuntimeOverridesDisabled()
	}
	if req.GetReason() == "" {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "reason is required")
	}
	actor := authn.SubjectFromContext(ctx, "")
	a.logger.Info("releasing sync lock", "actor", actor, "reason", req.GetReason())
	if err := a.store.ReleaseSyncLock(ctx, actor, req.GetReason()); err != nil {
		if errors.Is(err, ErrSyncNotLocked) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error()).WithCause(err)
		}
		return nil, mapStoreErr(err)
	}
	return &pbflagsv1.ReleaseSyncLockResponse{}, nil
}

// GetSyncLock is gated by --allow-runtime-overrides for symmetry with
// Acquire/Release: if the feature isn't on, no part of the lock surface is
// addressable.
func (a *AdminService) GetSyncLock(ctx context.Context, _ *pbflagsv1.GetSyncLockRequest) (*pbflagsv1.GetSyncLockResponse, error) {
	if !a.allowRuntimeOverrides {
		return nil, errRuntimeOverridesDisabled()
	}
	info, err := a.store.GetSyncLock(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	resp := &pbflagsv1.GetSyncLockResponse{}
	if info != nil {
		resp.Held = true
		resp.Actor = info.Actor
		resp.Reason = info.Reason
		resp.HeldSince = timestamppb.New(info.CreatedAt)
	}
	return resp, nil
}

// ── Condition override RPCs ─────────────────────────────────────────

func (a *AdminService) SetConditionOverride(ctx context.Context, req *pbflagsv1.SetConditionOverrideRequest) (*pbflagsv1.SetConditionOverrideResponse, error) {
	if !a.allowRuntimeOverrides {
		return nil, errRuntimeOverridesDisabled()
	}
	if req.GetFlagId() == "" {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "flag_id is required")
	}
	if req.GetValue() == nil {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "value is required")
	}
	if req.GetReason() == "" {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "reason is required")
	}
	source := SourceProtoToString(req.GetSource())
	actor := authn.SubjectFromContext(ctx, "")

	var condIdx *int32
	if req.ConditionIndex != nil {
		v := req.GetConditionIndex()
		condIdx = &v
	}

	a.logger.Info("setting condition override",
		"flag_id", req.GetFlagId(), "cond_index", formatCondIndex(condIdx),
		"actor", actor, "source", source)

	// Look up the original chain value (or static default) for the response.
	// Done before the write so a concurrent sync that clears overrides won't
	// race with this read.
	flag, _, gErr := a.store.GetFlag(ctx, req.GetFlagId())
	if gErr != nil {
		return nil, connect.NewError(connect.CodeInternal, gErr.Error()).WithCause(gErr)
	}
	if flag == nil {
		return nil, connect.Errorf(connect.CodeNotFound, "flag %s not found", req.GetFlagId())
	}
	if vErr := validateConditionIndex(flag, condIdx); vErr != nil {
		return nil, vErr
	}
	var originalValue *pbflagsv1.FlagValue
	if condIdx == nil {
		originalValue = flag.GetDefaultValue()
	} else {
		idx := int(*condIdx)
		originalValue = flag.GetConditions()[idx].GetValue()
	}

	prev, err := a.store.SetConditionOverride(ctx, req.GetFlagId(), condIdx, req.GetValue(), source, actor, req.GetReason())
	if err != nil {
		return nil, mapStoreErr(err)
	}

	resp := &pbflagsv1.SetConditionOverrideResponse{
		OriginalValue:         originalValue,
		PreviousOverrideValue: prev,
	}
	managed, mgErr := a.store.IsConfigManaged(ctx, req.GetFlagId())
	if mgErr == nil && managed {
		resp.Warning = "this flag is managed by config-as-code; the next successful sync will clear this override"
	}
	return resp, nil
}

func (a *AdminService) ClearConditionOverride(ctx context.Context, req *pbflagsv1.ClearConditionOverrideRequest) (*pbflagsv1.ClearConditionOverrideResponse, error) {
	if !a.allowRuntimeOverrides {
		return nil, errRuntimeOverridesDisabled()
	}
	if req.GetFlagId() == "" {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "flag_id is required")
	}
	if req.GetReason() == "" {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "reason is required")
	}
	actor := authn.SubjectFromContext(ctx, "")

	var condIdx *int32
	if req.ConditionIndex != nil {
		v := req.GetConditionIndex()
		condIdx = &v
	}

	// Validate condition_index against the chain shape before touching
	// the store. Symmetric with SetConditionOverride: callers should not
	// be able to address an "otherwise" row by index — that override
	// shape can never have been created in the first place.
	if condIdx != nil {
		flag, _, gErr := a.store.GetFlag(ctx, req.GetFlagId())
		if gErr != nil {
			return nil, connect.NewError(connect.CodeInternal, gErr.Error()).WithCause(gErr)
		}
		if flag == nil {
			return nil, connect.Errorf(connect.CodeNotFound, "flag %s not found", req.GetFlagId())
		}
		if vErr := validateConditionIndex(flag, condIdx); vErr != nil {
			return nil, vErr
		}
	}

	a.logger.Info("clearing condition override",
		"flag_id", req.GetFlagId(), "cond_index", formatCondIndex(condIdx), "actor", actor, "reason", req.GetReason())
	if err := a.store.ClearConditionOverride(ctx, req.GetFlagId(), condIdx, actor, req.GetReason()); err != nil {
		return nil, mapStoreErr(err)
	}
	return &pbflagsv1.ClearConditionOverrideResponse{}, nil
}

func (a *AdminService) ClearAllConditionOverrides(ctx context.Context, req *pbflagsv1.ClearAllConditionOverridesRequest) (*pbflagsv1.ClearAllConditionOverridesResponse, error) {
	if !a.allowRuntimeOverrides {
		return nil, errRuntimeOverridesDisabled()
	}
	if req.GetFlagId() == "" {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "flag_id is required")
	}
	if req.GetReason() == "" {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "reason is required")
	}
	actor := authn.SubjectFromContext(ctx, "")
	a.logger.Info("clearing all condition overrides", "flag_id", req.GetFlagId(), "actor", actor, "reason", req.GetReason())
	count, err := a.store.ClearAllConditionOverrides(ctx, req.GetFlagId(), actor, req.GetReason())
	if err != nil {
		return nil, mapStoreErr(err)
	}
	return &pbflagsv1.ClearAllConditionOverridesResponse{ClearedCount: int32(count)}, nil
}

func (a *AdminService) ListConditionOverrides(ctx context.Context, req *pbflagsv1.ListConditionOverridesRequest) (*pbflagsv1.ListConditionOverridesResponse, error) {
	if !a.allowRuntimeOverrides {
		return nil, errRuntimeOverridesDisabled()
	}
	filter := OverrideListFilter{
		FlagID: req.GetFlagId(),
		Actor:  req.GetActor(),
	}
	if s := req.GetMinAgeSeconds(); s > 0 {
		filter.MinAge = time.Duration(s) * time.Second
	}
	overrides, err := a.store.ListAllOverrides(ctx, filter)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	resp := &pbflagsv1.ListConditionOverridesResponse{}
	for _, o := range overrides {
		entry := &pbflagsv1.ConditionOverrideListEntry{
			FlagId:        o.FlagID,
			OverrideValue: o.Value,
			Source:        sourceStringToProto(o.Source),
			Actor:         o.Actor,
			Reason:        o.Reason,
			CreatedAt:     timestamppb.New(o.CreatedAt),
		}
		if o.ConditionIndex != nil {
			entry.ConditionIndex = o.ConditionIndex
		}
		resp.Entries = append(resp.Entries, entry)
	}
	return resp, nil
}

func errRuntimeOverridesDisabled() error {
	return connect.NewError(connect.CodePermissionDenied,
		"runtime overrides are disabled on this server (start with --allow-runtime-overrides=true to enable state-changing RPCs)")
}

// validateConditionIndex enforces the chain-shape invariants for
// override addressing (pb-wff.20):
//
//  1. condition_index, if set, must be in [0, len(chain)).
//  2. condition_index must NOT point at the trailing "otherwise" row
//     (a cond entry with empty CEL). The otherwise row IS the
//     fallback at evaluation time, so any override on the compiled
//     default must use the NULL form (omit condition_index). This
//     prevents two distinct rows in condition_overrides from
//     representing the same evaluation effect.
//
// nil condIdx is always valid (overrides the static / compiled default).
func validateConditionIndex(flag *pbflagsv1.FlagDetail, condIdx *int32) error {
	if condIdx == nil {
		return nil
	}
	chain := flag.GetConditions()
	idx := int(*condIdx)
	if idx < 0 || idx >= len(chain) {
		return connect.Errorf(connect.CodeInvalidArgument,
			"condition_index %d out of range (chain has %d conditions)", idx, len(chain))
	}
	if chain[idx].GetCel() == "" {
		return connect.Errorf(connect.CodeInvalidArgument,
			"condition[%d] is the 'otherwise' fallback row; omit condition_index to override the default", idx)
	}
	return nil
}

// mapStoreErr translates store-layer sentinel errors to Connect codes.
// Replaced the old substring matcher; new errors should be added by
// wrapping ErrFlagNotFound / ErrOverrideNotFound / ErrInvalidArgument
// in the store, not by tweaking strings here.
func mapStoreErr(err error) error {
	switch {
	case errors.Is(err, ErrFlagNotFound), errors.Is(err, ErrOverrideNotFound):
		return connect.NewError(connect.CodeNotFound, err.Error()).WithCause(err)
	case errors.Is(err, ErrInvalidArgument):
		return connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	default:
		return connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
}

// ── Launch conversion helpers ───────────────────────────────────────

func launchesToProto(launches []Launch) []*pbflagsv1.LaunchDetail {
	out := make([]*pbflagsv1.LaunchDetail, len(launches))
	for i := range launches {
		out[i] = launchToProto(&launches[i])
	}
	return out
}

func launchToProto(l *Launch) *pbflagsv1.LaunchDetail {
	d := &pbflagsv1.LaunchDetail{
		LaunchId:         l.LaunchID,
		Dimension:        l.Dimension,
		RampPercentage:   int32(l.RampPct),
		RampSource:       l.RampSource,
		Status:           l.Status,
		AffectedFeatures: l.AffectedFeatures,
		CreatedAt:        timestamppb.New(l.CreatedAt),
		UpdatedAt:        timestamppb.New(l.UpdatedAt),
		RampSteps:        l.RampSteps,
	}
	if l.ScopeFeatureID != nil {
		d.ScopeFeatureId = *l.ScopeFeatureID
	}
	if l.Description != nil {
		d.Description = *l.Description
	}
	if l.KilledAt != nil {
		d.KilledAt = timestamppb.New(*l.KilledAt)
	}
	return d
}
