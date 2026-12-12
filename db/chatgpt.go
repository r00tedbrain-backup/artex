package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Autumn-27/artex/chatgptoauth"
	"github.com/Autumn-27/artex/codexlocal"
	"github.com/google/uuid"
)

const chatGPTKeyHint = "ChatGPT subscription"

func profileKeyHint(key, previous string) string {
	if codexlocal.IsConnection(key) {
		return codexlocal.KeyHint
	}
	if chatgptoauth.IsCredentials(key) {
		return chatGPTKeyHint
	}
	if len(key) >= 4 {
		return "…" + key[len(key)-4:]
	}
	return previous
}

func validateChatGPTProfile(p *LLMProfile) error {
	if !chatgptoauth.IsCredentials(p.APIKey) {
		return nil
	}
	if _, err := chatgptoauth.Decode(p.APIKey); err != nil {
		return errors.New("invalid ChatGPT connection credentials")
	}
	base := strings.TrimRight(strings.TrimSuffix(strings.TrimRight(p.BaseURL, "/"), "/responses"), "/")
	if p.Format != "openai-responses" || base != chatgptoauth.APIBaseURL || p.Proxy != "" {
		return errors.New("ChatGPT connections require the official OpenAI Responses endpoint and no custom proxy")
	}
	return nil
}

// ChatGPTRegistration contains public registration metadata, never bearer tokens.
type ChatGPTRegistration struct {
	ClientID  string `json:"client_id"`
	HostID    string `json:"host_id"`
	Issuer    string `json:"issuer,omitempty"`
	Subject   string `json:"subject,omitempty"`
	ProfileID int64  `json:"profile_id,omitempty"`
}

func (d *DB) ChatGPTInstallationID(ctx context.Context) (string, error) {
	const key = "chatgpt.installation_id"
	var id string
	err := d.QueryRowContext(ctx, `INSERT INTO settings(key,value) VALUES($1,$2)
ON CONFLICT(key) DO UPDATE SET value=settings.value RETURNING value`,
		key, "urn:uuid:"+uuid.NewString()).Scan(&id)
	return id, err
}

func (d *DB) ChatGPTRegistration(key string) (ChatGPTRegistration, error) {
	raw, found, err := d.GetSetting("chatgpt.registration." + key)
	if err != nil || !found {
		return ChatGPTRegistration{}, err
	}
	var registration ChatGPTRegistration
	err = json.Unmarshal([]byte(raw), &registration)
	return registration, err
}

// RetainChatGPTRegistration never replaces a registration another process saved.
// Returning the current mapping also prevents a stale pending login from erasing
// a successfully verified account/profile association.
func (d *DB) RetainChatGPTRegistration(ctx context.Context, key, clientID, hostID string) (ChatGPTRegistration, error) {
	raw, err := json.Marshal(ChatGPTRegistration{ClientID: clientID, HostID: hostID})
	if err != nil {
		return ChatGPTRegistration{}, err
	}
	var stored string
	err = d.QueryRowContext(ctx, `INSERT INTO settings(key,value) VALUES($1,$2)
ON CONFLICT(key) DO UPDATE SET value=settings.value RETURNING value`,
		"chatgpt.registration."+key, string(raw)).Scan(&stored)
	if err != nil {
		return ChatGPTRegistration{}, err
	}
	var current ChatGPTRegistration
	if json.Unmarshal([]byte(stored), &current) != nil || current.ClientID != clientID || current.HostID != hostID {
		return ChatGPTRegistration{}, errors.New("ChatGPT registration changed; restart sign-in with this connection name")
	}
	return current, nil
}

// SaveChatGPTConnection commits credentials and their validated registration
// mapping together. A failed metadata write cannot leave an orphaned profile.
func (d *DB) SaveChatGPTConnection(ctx context.Context, key, name, model string, credentials chatgptoauth.Credentials) (int64, error) {
	encoded, err := chatgptoauth.Encode(credentials)
	if err != nil {
		return 0, err
	}
	sealed, err := sealSecret(colLLMKey, encoded)
	if err != nil {
		return 0, err
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key=$1 FOR UPDATE`,
		"chatgpt.registration."+key).Scan(&raw)
	if err != nil {
		return 0, err
	}
	var registration ChatGPTRegistration
	if json.Unmarshal([]byte(raw), &registration) != nil ||
		registration.ClientID != credentials.ClientID || registration.HostID != credentials.HostID ||
		(registration.Subject != "" && (registration.Subject != credentials.Subject || registration.Issuer != credentials.Issuer)) {
		return 0, errors.New("ChatGPT account or registration changed during sign-in")
	}
	id := registration.ProfileID
	if id != 0 {
		current, err := lockedChatGPTCredentials(ctx, tx, id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			id = 0 // The local profile was deleted, not the OpenAI client.
		case err != nil:
			return 0, err
		case !sameChatGPTIdentity(current, credentials):
			return 0, errors.New("the saved ChatGPT profile belongs to a different registration")
		default:
			if err := writeChatGPTCredentials(ctx, tx, id, credentials); err != nil {
				return 0, err
			}
		}
	}
	if id == 0 {
		err := tx.QueryRowContext(ctx, `INSERT INTO llm_profiles
(name,format,base_url,model,api_key,api_key_hint,streaming,pool_exclude)
VALUES($1,'openai-responses',$2,$3,$4,$5,true,true) RETURNING id`,
			name, chatgptoauth.APIBaseURL, model, sealed, chatGPTKeyHint).Scan(&id)
		if err != nil {
			return 0, err
		}
	}
	registration.Issuer, registration.Subject, registration.ProfileID = credentials.Issuer, credentials.Subject, id
	updated, err := json.Marshal(registration)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE settings SET value=$1 WHERE key=$2`,
		string(updated), "chatgpt.registration."+key); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

// A value containing only a DB pointer and row ID keeps agent.Config comparable.
// The PostgreSQL row lock coordinates rotating refresh tokens across processes.
type chatGPTProfileTokens struct {
	db *DB
	id int64
}

func (d *DB) ChatGPTTokenSource(id int64) chatgptoauth.TokenSource {
	return chatGPTProfileTokens{db: d, id: id}
}

func (source chatGPTProfileTokens) Token(ctx context.Context) (string, error) {
	return source.token(ctx, chatgptoauth.NewClient().Refresh)
}

func (source chatGPTProfileTokens) token(ctx context.Context, refresh func(context.Context, chatgptoauth.Credentials) (chatgptoauth.Credentials, error)) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// Once a rotating refresh starts, losing the HTTP caller must not roll
	// back the replacement token. Bound the entire lock/refresh/commit instead.
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	tx, err := source.db.BeginTx(opCtx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	current, err := lockedChatGPTCredentials(opCtx, tx, source.id)
	if err != nil {
		return "", err
	}
	if current.ExpiresAt <= time.Now().Add(90*time.Second).Unix() {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		updated, err := refresh(opCtx, current)
		if err != nil {
			return "", err
		}
		if !sameChatGPTIdentity(current, updated) {
			return "", errors.New("ChatGPT refresh changed the registered identity")
		}
		if err := writeChatGPTCredentials(opCtx, tx, source.id, updated); err != nil {
			return "", err
		}
		current = updated
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return current.AccessToken, nil
}

func lockedChatGPTCredentials(ctx context.Context, tx *sql.Tx, id int64) (chatgptoauth.Credentials, error) {
	var encrypted, format, base, proxy string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(api_key,''),format,COALESCE(base_url,''),COALESCE(proxy,'')
FROM llm_profiles WHERE id=$1 FOR UPDATE`, id).Scan(&encrypted, &format, &base, &proxy)
	if err != nil {
		return chatgptoauth.Credentials{}, err
	}
	if format != "openai-responses" || strings.TrimRight(base, "/") != chatgptoauth.APIBaseURL || proxy != "" {
		return chatgptoauth.Credentials{}, errors.New("ChatGPT profile route changed; reconnect the account")
	}
	plain, err := openSecret(colLLMKey, encrypted)
	if err != nil {
		return chatgptoauth.Credentials{}, err
	}
	return chatgptoauth.Decode(plain)
}

func sameChatGPTIdentity(a, b chatgptoauth.Credentials) bool {
	return a.ClientID == b.ClientID && a.HostID == b.HostID && a.Issuer == b.Issuer && a.Subject == b.Subject
}

func writeChatGPTCredentials(ctx context.Context, tx *sql.Tx, id int64, credentials chatgptoauth.Credentials) error {
	encoded, err := chatgptoauth.Encode(credentials)
	if err != nil {
		return err
	}
	sealed, err := sealSecret(colLLMKey, encoded)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE llm_profiles SET api_key=$1,api_key_hint=$2 WHERE id=$3`,
		sealed, chatGPTKeyHint, id)
	return err
}
