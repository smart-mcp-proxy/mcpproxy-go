package oauth

import (
	"context"

	"go.uber.org/zap"
)

// TokenSaveResult says what became of a token response that was being stored
// (GH #1827). It is a closed set, safe to log.
type TokenSaveResult string

const (
	// TokenSaveSaved: the token was written.
	TokenSaveSaved TokenSaveResult = "saved"
	// TokenSaveSuperseded: a refresh flight's result was dropped because the
	// stored refresh token or client ID no longer matches the one the flight
	// started with, or the record is gone (for example after a sign-in,
	// another flight, a sign-out or connection recovery).
	TokenSaveSuperseded TokenSaveResult = "superseded"
	// TokenSaveInstanceReplaced: the server instance was removed, replaced
	// or reconfigured, so nothing was written.
	TokenSaveInstanceReplaced TokenSaveResult = "instance_replaced"
	// TokenSaveCancelled: the request's context ended (the flight's deadline,
	// or the first attempt's with refresh_replay_enabled) before the token
	// could be stored.
	TokenSaveCancelled TokenSaveResult = "cancelled"
	// TokenSaveFailed: reading or writing the stored record failed.
	TokenSaveFailed TokenSaveResult = "failed"
)

// RefreshFlightLogFields returns the flight number and trigger of the refresh
// flight ctx belongs to (flight 0, trigger "none" outside one), so a log line
// can be matched to the "OAuth refresh flight started" line (GH #1827).
func RefreshFlightLogFields(ctx context.Context) []zap.Field {
	info, _ := RefreshFlightInfoFrom(ctx)
	trigger := string(info.Trigger)
	if trigger == "" {
		trigger = "none"
	}
	return []zap.Field{zap.Uint64("flight", info.Flight), zap.String("trigger", trigger)}
}

// LogTokenSave records what became of one token response that was being
// stored (GH #1827): written, dropped as superseded, dropped for a replaced
// instance, cancelled, or failed (reading or writing the record).
// refreshTokenChanged (meaningful only for TokenSaveSaved) reports that the
// saved refresh token is non-empty and differs from the previously stored
// one, which may have been empty (a first sign-in). It
// logs no token, code or error text. A nil logger logs nothing.
func LogTokenSave(ctx context.Context, logger *zap.Logger, server string, result TokenSaveResult, refreshTokenChanged bool) {
	if logger == nil {
		return
	}
	fields := append([]zap.Field{zap.String("server", server), zap.String("result", string(result))},
		RefreshFlightLogFields(ctx)...)
	fields = append(fields, zap.Bool("refresh_token_changed", refreshTokenChanged))
	logger.Info("OAuth token save finished", fields...)
}
