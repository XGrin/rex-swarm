package adapter

import "regexp"

// RateLimit is the optional adapter section that names the measured output of a
// harness when it stops making progress: quota errors the Monitor may treat as
// a handoff trigger, and authentication errors it must leave to a person. Both
// lists start empty for an adapter that has not been measured, because a guessed
// pattern would let the Monitor switch models on vague signals (§13.2).
type RateLimit struct {
	Patterns     []string `yaml:"patterns,omitempty"`
	AuthPatterns []string `yaml:"auth_patterns,omitempty"`
}

// RateLimitKind is what a terminal capture showed.
type RateLimitKind int

const (
	// RateLimitNone means the capture matched no measured pattern. The signal
	// stays unknown and the Monitor takes no action.
	RateLimitNone RateLimitKind = iota
	// RateLimitExceeded means a measured quota-error pattern matched.
	RateLimitExceeded
	// RateLimitAuth means a measured authentication/authorization pattern
	// matched; a person has to fix the credentials.
	RateLimitAuth
)

// RateLimitMatch is a classification together with the pattern that decided it.
type RateLimitMatch struct {
	Kind    RateLimitKind
	Pattern string
}

// Empty reports whether the adapter declares no measured output patterns.
func (r RateLimit) Empty() bool {
	return len(r.Patterns) == 0 && len(r.AuthPatterns) == 0
}

// Compile validates every declared pattern.
func (r RateLimit) Compile() error {
	for _, list := range [][]string{r.Patterns, r.AuthPatterns} {
		for _, pattern := range list {
			if _, err := regexp.Compile(pattern); err != nil {
				return err
			}
		}
	}
	return nil
}

// Classify matches text against the measured patterns. Quota patterns win over
// authentication patterns so an error that mentions both is not mistaken for a
// credential problem. No match is RateLimitNone.
func (r RateLimit) Classify(text string) RateLimitMatch {
	for _, pattern := range r.Patterns {
		if match, err := regexp.MatchString(pattern, text); err == nil && match {
			return RateLimitMatch{Kind: RateLimitExceeded, Pattern: pattern}
		}
	}
	for _, pattern := range r.AuthPatterns {
		if match, err := regexp.MatchString(pattern, text); err == nil && match {
			return RateLimitMatch{Kind: RateLimitAuth, Pattern: pattern}
		}
	}
	return RateLimitMatch{Kind: RateLimitNone}
}

// ClassifyRateLimit classifies a terminal capture with the adapter's measured
// patterns. An adapter without patterns never matches.
func (a *Adapter) ClassifyRateLimit(text string) RateLimitMatch {
	return a.RateLimit.Classify(text)
}
