package hub

// Internals the tests use.

var (
	Meters                 = meters
	LoadPct                = loadPct
	ExtraUsageOn           = extraUsageOn
	SessionIdle            = sessionIdle
	BuildAuthorizeURL      = buildAuthorizeURL
	ParsePastedCode        = parsePastedCode
	OAuthFromTokenResponse = oauthFromTokenResponse
	ProfileSummary         = profileSummary
)

const (
	OAuthAuthorizeURL = oauthAuthorizeURL
	OAuthClientID     = oauthClientID
	OAuthRedirectURI  = oauthRedirectURI
)

// NoDelayedTicks stops edits from scheduling a background check.
func (m *Manager) NoDelayedTicks() { m.noDelayedTicks = true }

func (o *OAuth) Extra() []string { return o.extra.Keys() }
