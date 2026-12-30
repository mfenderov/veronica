package auth

import "github.com/mfenderov/veronica/internal/osutil"

// GatewayTokenEnv names the environment variable that holds the shared gateway token.
const GatewayTokenEnv = osutil.GatewayTokenEnv

// ErrGatewayTokenMissing reports that no gateway token was configured.
var ErrGatewayTokenMissing = osutil.ErrGatewayTokenMissing

// LoadGatewayToken delegates to osutil.LoadGatewayToken.
func LoadGatewayToken(path string) (string, error) {
	return osutil.LoadGatewayToken(path)
}
