package githubcopilot

import (
	"errors"
	"net"
	"net/url"
	"strings"
)

func validateEndpointAPI(raw, githubHost string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("githubcopilot: endpoint api is not a valid URL")
	}
	if err := validateEndpointURL(u, raw); err != nil {
		return "", err
	}
	host := strings.ToLower(u.Hostname())
	if !endpointHostAllowed(host, githubHost) {
		return "", errors.New("githubcopilot: endpoint api host is not allowed")
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	return "https://" + host + path, nil
}

func validateEndpointURL(u *url.URL, raw string) error {
	if !strings.EqualFold(u.Scheme, "https") {
		return errors.New("githubcopilot: endpoint api must use https")
	}
	if u.User != nil {
		return errors.New("githubcopilot: endpoint api must not include credentials")
	}
	if hasQueryOrFragment(u, raw) {
		return errors.New("githubcopilot: endpoint api must not include a query or fragment")
	}
	if !allowedEndpointPort(u.Port()) {
		return errors.New("githubcopilot: endpoint api port is not supported")
	}
	if !validEndpointHost(u.Hostname()) {
		return errors.New("githubcopilot: endpoint api host is not allowed")
	}
	return nil
}

func hasQueryOrFragment(u *url.URL, raw string) bool {
	return u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#")
}

func allowedEndpointPort(port string) bool {
	return port == "" || port == "443"
}

func validEndpointHost(host string) bool {
	return host != "" && net.ParseIP(host) == nil
}

func endpointHostAllowed(host, githubHost string) bool {
	if githubHost == defaultGitHubHost {
		return validCopilotHost(host)
	}
	if !gheHostPattern.MatchString(githubHost) {
		return false
	}
	return host == "copilot-api."+githubHost
}

func validCopilotHost(host string) bool {
	return strings.HasSuffix(host, ".githubcopilot.com") &&
		!strings.HasPrefix(host, ".") &&
		!strings.Contains(host, "..")
}
