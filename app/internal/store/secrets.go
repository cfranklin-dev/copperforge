package store

import (
	"context"
	"fmt"
)

// KnownSecrets returns every secret Copperforge stores (API key, forge and
// Cloudflare tokens, project git tokens and keys, sync and webhook tokens,
// notification URLs and tokens, legacy deployment credentials, the secret values of saved .env files), so text
// leaving the instance can be scrubbed of them (issue #168). Empty values
// are left out.
func (s *Store) KnownSecrets(ctx context.Context) ([]string, error) {
	queries := []string{
		`SELECT value FROM settings WHERE key IN ('` + SettingAPIKey + `', '` + SettingForgejoToken + `', '` + SettingCloudflareToken + `')`,
		`SELECT git_token FROM projects`,
		`SELECT ssh_private_key FROM projects`,
		`SELECT sync_token FROM projects`,
		`SELECT webhook_token FROM workflows`,
		`SELECT url FROM notification_targets`,
		`SELECT token FROM notification_targets`,
		`SELECT ssh_private_key FROM project_deployments`,
		`SELECT api_token FROM project_deployments`,
	}
	var out []string
	for _, q := range queries {
		rows, err := s.db.R.QueryContext(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("secrets: %w", err)
		}
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				rows.Close()
				return nil, err
			}
			if v != "" {
				out = append(out, v)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	env, err := s.envSecrets(ctx, 0) // issue #183
	if err != nil {
		return nil, fmt.Errorf("secrets: %w", err)
	}
	return append(out, env...), nil
}
