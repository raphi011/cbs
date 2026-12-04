package api

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/core/internal/assets"
	"github.com/raphi011/cbs/core/internal/calendar"
	"github.com/raphi011/cbs/core/internal/commandlog"
	"github.com/raphi011/cbs/core/internal/intents"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

// enumText is the name of an enum value as events and tables have it:
// ASSET_STATUS_DELISTED is delisted.
func enumText(prefix string, v fmt.Stringer) string {
	return strings.ToLower(strings.TrimPrefix(v.String(), prefix))
}

// The asset enums of Core's contract have the numbers of the Ledger's
// (TestAssetEnums), so a value is cast.

func (s *Service) AddAsset(ctx context.Context, req *connect.Request[corev1.AddAssetRequest]) (*connect.Response[corev1.AddAssetResponse], error) {
	m := req.Msg
	if err := text("code", m.GetCode()); err != nil {
		return nil, err
	}
	if _, known := corev1.AssetClass_name[int32(m.GetClass())]; !known || m.GetClass() == corev1.AssetClass_ASSET_CLASS_UNSPECIFIED {
		return nil, invalid("class: must be set")
	}
	if m.GetScale() < 0 || m.GetScale() > 38 {
		return nil, invalid("scale: must be 0 to 38")
	}
	if _, known := corev1.Rounding_name[int32(m.GetRounding())]; !known || m.GetRounding() == corev1.Rounding_ROUNDING_UNSPECIFIED {
		return nil, invalid("rounding: must be set")
	}
	if minUnit, err := money.Parse(m.GetMinUnit()); err != nil || minUnit.Sign() <= 0 {
		return nil, invalid("min_unit: must be an integer greater than 0 in canonical form")
	}
	calendarID, err := parseID("calendar_id", m.GetCalendarId())
	if err != nil {
		return nil, err
	}
	resp := &corev1.AddAssetResponse{}
	hash := commandlog.Hash("AddAsset", m.GetCode(), m.GetClass().String(), fmt.Sprint(m.GetScale()), m.GetRounding().String(), m.GetMinUnit(), calendarID.String())
	err = s.run(ctx, req.Header(), m.GetMeta(), "AddAsset", hash, resp,
		func(tx pgx.Tx, tenantID id.ID, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
			if _, found, err := calendar.Lock(ctx, tx, calendarID); err != nil {
				return prepared{}, err
			} else if !found {
				resp.RejectionReason = "calendar_not_found"
			} else if free, err := assets.Begin(ctx, tx, tenantID, m.GetCode()); err != nil {
				return prepared{}, err
			} else if !free {
				resp.RejectionReason = "asset_code_exists"
			}
			return prepared{rejection: resp.RejectionReason, ledgerRequest: &ledgerv1.CreateAssetRequest{
				Meta: ledgerMeta, Code: m.GetCode(), Class: ledgerv1.AssetClass(m.GetClass()), Scale: m.GetScale(),
				Rounding: ledgerv1.Rounding(m.GetRounding()), MinUnit: m.GetMinUnit(), CalendarId: calendarID.String(),
			}}, nil
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func applyAddAsset(ctx context.Context, s *Service, tx pgx.Tx, in intents.Intent, answer proto.Message) (proto.Message, string, error) {
	var sent ledgerv1.CreateAssetRequest
	if err := proto.Unmarshal(in.LedgerRequest, &sent); err != nil {
		return nil, "", err
	}
	assetID, err := id.Parse(answer.(*ledgerv1.CreateAssetResponse).GetAssetId())
	if err != nil {
		return nil, "", fmt.Errorf("intent %s: %w", in.IntentID, err)
	}
	if err := assets.Added(ctx, tx, sent.GetCode(), assetID); err != nil {
		return nil, "", err
	}
	err = s.emit(ctx, tx, in.TenantID, assetID, originOf(in), func(e *eventsv1.Event) {
		e.Payload = &eventsv1.Event_AssetAdded{AssetAdded: &eventsv1.AssetAdded{
			AssetId: assetID.String(), Code: sent.GetCode(), Class: enumText("ASSET_CLASS_", sent.GetClass()), Scale: sent.GetScale(),
			Rounding: enumText("ROUNDING_", sent.GetRounding()), MinUnit: sent.GetMinUnit(), CalendarId: sent.GetCalendarId(),
		}}
	})
	return &corev1.AddAssetResponse{AssetId: assetID.String()}, "", err
}

func (s *Service) SetAssetStatus(ctx context.Context, req *connect.Request[corev1.SetAssetStatusRequest]) (*connect.Response[corev1.SetAssetStatusResponse], error) {
	m := req.Msg
	assetID, err := parseID("asset_id", m.GetAssetId())
	if err != nil {
		return nil, err
	}
	if m.GetStatus() != corev1.AssetStatus_ASSET_STATUS_ACTIVE && m.GetStatus() != corev1.AssetStatus_ASSET_STATUS_DELISTED {
		return nil, invalid("status: must be active or delisted")
	}
	resp := &corev1.SetAssetStatusResponse{}
	hash := commandlog.Hash("SetAssetStatus", assetID.String(), m.GetStatus().String())
	err = s.run(ctx, req.Header(), m.GetMeta(), "SetAssetStatus", hash, resp,
		func(tx pgx.Tx, _ id.ID, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
			a, found, err := assets.Lock(ctx, tx, assetID)
			switch {
			case err != nil:
				return prepared{}, err
			case !found:
				resp.RejectionReason = "asset_not_found"
				return prepared{rejection: resp.RejectionReason}, nil
			case a.Status == enumText("ASSET_STATUS_", m.GetStatus()):
				return prepared{}, nil // it has this status: nothing changes, no event
			}
			return prepared{ledgerRequest: &ledgerv1.SetAssetStatusRequest{
				Meta: ledgerMeta, AssetId: assetID.String(), Status: ledgerv1.AssetStatus(m.GetStatus()),
			}}, nil
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func applySetAssetStatus(ctx context.Context, s *Service, tx pgx.Tx, in intents.Intent, _ proto.Message) (proto.Message, string, error) {
	var sent ledgerv1.SetAssetStatusRequest
	if err := proto.Unmarshal(in.LedgerRequest, &sent); err != nil {
		return nil, "", err
	}
	assetID, err := id.Parse(sent.GetAssetId())
	if err != nil {
		return nil, "", fmt.Errorf("intent %s: %w", in.IntentID, err)
	}
	a, found, err := assets.Lock(ctx, tx, assetID)
	if err != nil {
		return nil, "", fmt.Errorf("intent %s: asset %s: %w", in.IntentID, assetID, err)
	} else if !found {
		return nil, "", fmt.Errorf("intent %s: asset %s is not known to Core", in.IntentID, assetID)
	}
	status := enumText("ASSET_STATUS_", sent.GetStatus())
	if err := assets.SetStatus(ctx, tx, assetID, status); err != nil {
		return nil, "", err
	}
	err = s.emit(ctx, tx, in.TenantID, assetID, originOf(in), func(e *eventsv1.Event) {
		e.Payload = &eventsv1.Event_AssetStatusChanged{AssetStatusChanged: &eventsv1.AssetStatusChanged{
			AssetId: assetID.String(), Code: a.Code, Status: status,
		}}
	})
	return &corev1.SetAssetStatusResponse{}, "", err
}
