package llmengine

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

type authCredential struct {
	value      string
	fromBearer bool
	malformed  bool
}

func extractAuthCredential(r *http.Request) authCredential {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if auth == "" {
		return authCredential{value: strings.TrimSpace(r.Header.Get("x-api-key"))}
	}
	fields := strings.Fields(auth)
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return authCredential{malformed: true}
	}
	return authCredential{value: fields[1], fromBearer: true}
}

func (e *Engine) resolveZone(r *http.Request) (llmdomain.Zone, *apiError) {
	cred := extractAuthCredential(r)
	if cred.malformed {
		return "", authenticationError("invalid authentication token")
	}
	if cred.value == "" {
		return e.resolveUnauthenticatedZone(r.PathValue("zone"))
	}
	return e.resolveTokenZone(r, cred)
}

func (e *Engine) resolveTokenZone(r *http.Request, cred authCredential) (llmdomain.Zone, *apiError) {
	if e.zoneTokens != nil {
		zoneToken, apiErr := e.lookupZoneToken(r.Context(), cred.value)
		if apiErr != nil {
			return "", apiErr
		}
		if zoneToken != nil {
			return e.authorizeZoneToken(*zoneToken, r.PathValue("zone"))
		}
	}
	if e.matchesGatewayToken(cred) {
		return e.resolveConfiguredZone(r.PathValue("zone"))
	}
	return "", authenticationError("invalid authentication token")
}

func (e *Engine) lookupZoneToken(ctx context.Context, token string) (*llmdomain.ZoneToken, *apiError) {
	hash := sha256.Sum256([]byte(token))
	zoneToken, err := e.zoneTokens.LookupZoneToken(ctx, hash[:])
	if err == nil {
		return zoneToken, nil
	}
	if errors.Is(err, llmdomain.ErrTokenNotFound) {
		return nil, nil
	}
	return nil, &apiError{
		status:  http.StatusServiceUnavailable,
		kind:    errorTypeAPI,
		message: "auth store unavailable",
	}
}

func (e *Engine) authorizeZoneToken(zoneToken llmdomain.ZoneToken, pathZone string) (llmdomain.Zone, *apiError) {
	if pathZone != "" && string(zoneToken.Zone) != pathZone {
		return "", permissionError("zone token does not match path zone")
	}
	if !e.zoneConfigured(zoneToken.Zone) {
		return "", permissionError("token zone is not configured")
	}
	return zoneToken.Zone, nil
}

func (e *Engine) matchesGatewayToken(cred authCredential) bool {
	if !cred.fromBearer || e.gatewayToken == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(cred.value), []byte(e.gatewayToken)) == 1
}

func (e *Engine) resolveUnauthenticatedZone(pathZone string) (llmdomain.Zone, *apiError) {
	if !e.loopback {
		return "", authenticationError("authentication required")
	}
	return e.resolveConfiguredZone(pathZone)
}

func (e *Engine) resolveConfiguredZone(pathZone string) (llmdomain.Zone, *apiError) {
	if pathZone == "" {
		return e.defaultZoneOrError()
	}
	return e.zoneByName(pathZone)
}

func (e *Engine) defaultZoneOrError() (llmdomain.Zone, *apiError) {
	if e.defaultZone == "" {
		return "", &apiError{
			status:  http.StatusBadRequest,
			kind:    errorTypeInvalidRequest,
			message: "zone required: use /z/<zone>/v1/... or set default_zone",
		}
	}
	return e.defaultZone, nil
}

func (e *Engine) zoneByName(raw string) (llmdomain.Zone, *apiError) {
	zone := llmdomain.Zone(raw)
	if !e.zoneConfigured(zone) {
		return "", &apiError{
			status:  http.StatusNotFound,
			kind:    errorTypeNotFound,
			message: "unknown zone",
		}
	}
	return zone, nil
}

func (e *Engine) zoneConfigured(zone llmdomain.Zone) bool {
	_, ok := e.zones[zone]
	return ok
}

func authenticationError(message string) *apiError {
	return &apiError{
		status:  http.StatusUnauthorized,
		kind:    errorTypeAuthentication,
		message: message,
	}
}

func permissionError(message string) *apiError {
	return &apiError{
		status:  http.StatusForbidden,
		kind:    errorTypePermission,
		message: message,
	}
}
