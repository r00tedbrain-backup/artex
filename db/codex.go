package db

import (
	"errors"
	"strings"

	"github.com/Autumn-27/artex/codexlocal"
)

func (d *DB) validateCodexProfile(p *LLMProfile) error {
	key := strings.TrimSpace(p.APIKey)
	if p.ID != 0 && key == "" {
		stored, err := d.ProfileByID(p.ID)
		if err != nil {
			return err
		}
		if stored != nil && codexlocal.IsConnection(stored.APIKey) {
			if p.Format != codexlocal.Format {
				return errors.New("enter new credentials when changing a Codex connection to a different provider")
			}
			key = stored.APIKey
		}
	}
	if p.Format != codexlocal.Format {
		if codexlocal.IsConnection(key) {
			return errors.New("a local Codex capability cannot be used with another provider")
		}
		return nil
	}
	if p.Proxy != "" || p.CustomHeaders != "" || p.UserAgent != "" || p.SessionHeaderKey != "" ||
		p.RatePerSecond != 0 || p.RatePerMinute != 0 || p.ThinkingType != "" ||
		(p.SessionHeaderMode != "" && p.SessionHeaderMode != "off") ||
		(p.SessionRecoveryMode != "" && p.SessionRecoveryMode != "off") ||
		(p.PromptCacheKeyMode != "" && p.PromptCacheKeyMode != "off") {
		return errors.New("Codex local connections do not accept proxies, custom headers, affinity, thinking toggles, or rate overrides")
	}
	if p.BaseURL == "" {
		p.BaseURL = codexlocal.DefaultURL
	}
	connection, err := codexlocal.Decode(p.BaseURL, key)
	if err != nil {
		return err
	}
	p.BaseURL = connection.Endpoint
	if p.APIKey != "" {
		p.APIKey, err = codexlocal.Encode(connection.Endpoint, connection.Token)
		if err != nil {
			return err
		}
	}
	p.APIKeyHint = codexlocal.KeyHint
	p.PoolExclude = true
	p.MaxTokens, p.MaxTokensField = 0, ""
	return nil
}
