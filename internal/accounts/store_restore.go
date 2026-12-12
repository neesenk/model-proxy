package accounts

import (
	"encoding/json"
	"fmt"
)

// Keychain→file restore (config `credentials:` switched back to file after a
// keychain-mode save): the pool file is metadata-only, so secret VALUES are
// read back from the keychain per entry and the plaintext pool file is
// rewritten (0600, atomic). This is the reverse of loadSnapshotKeychain's
// lazy migration; the forward direction is unchanged.
//
// Contract:
//   - PARTIAL restore never fails the whole pool: an account whose keychain
//     entry is missing (or whose backend is unreachable) keeps its metadata
//     and is reported via Snapshot.ReloginNeeded — it needs a fresh `login`.
//   - Only a FULL restore rewrites the pool file as plaintext; a partial
//     restore leaves the metadata file untouched so the report (and the
//     missing accounts' metadata) survives until the user re-logins.
//   - Restored keychain entries are KEPT, not deleted: deleting on a read
//     path risks destroying the only copy when the file write is later lost,
//     and `logout` is the normal deletion path.
//   - A mixed pool (some entries with secrets, some without) is NOT a
//     restore candidate: validatePool rejects it as before — that shape means
//     a hand-edited or half-written file, not a mode switch.

// isMetadataOnly reports whether p needs keychain hydration: no account carries
// API-key/AK/SK secrets AND at least one account lacks secrets (allowing
// hybrid OAuth pools where an oversize blob stayed inline alongside
// keychain-backed entries). Empty pools and all-inline OAuth pools return
// false.
func isMetadataOnly(p Pool) bool {
	if len(p.Accounts) == 0 {
		return false
	}
	missingSecret := false
	for _, a := range p.Accounts {
		if a.APIKey != "" || a.AccessKey != "" || a.SecretKey != "" {
			return false
		}
		if !IsOAuthAccount(a) || len(a.OAuth) == 0 {
			missingSecret = true
		}
	}
	return missingSecret
}

// restoreFromKeychain hydrates a metadata-only pool from the keychain under
// the file backend. See the file-level contract above.
func (s Store) restoreFromKeychain(name, providerID string, p Pool) (Snapshot, error) {
	restored := make([]Account, 0, len(p.Accounts))
	var relogin []Account
	for _, a := range p.Accounts {
		if len(a.OAuth) > 0 {
			// Already carries its blob inline (oversize fallback or hand
			// edit) — nothing to hydrate.
			restored = append(restored, a)
			continue
		}
		if IsOAuthAccount(a) {
			// OAuth account without its inline blob: the credential lives in
			// one keychain entry. No canonical-id recheck — OAuth ids are
			// anchored, not credential-derived.
			blob, err := s.keychainGetOAuthBlob(name, a.ID)
			if err != nil || len(blob) == 0 {
				relogin = append(relogin, a)
				continue
			}
			a.OAuth = blob
			restored = append(restored, a)
			continue
		}
		apiKey, err := keychainGet(keychainKey(name, a.ID, keychainFieldAPIKey))
		if err != nil || apiKey == "" {
			// Missing entry OR unreachable backend: the user chose file mode,
			// so keychain trouble must not take the restorable accounts down
			// with it — report and continue.
			relogin = append(relogin, a)
			continue
		}
		a.APIKey = apiKey
		if providerID != "volcengine" {
			// Metadata ids are also keychain namespaces. A non-canonical id
			// cannot be normalized only in the plaintext pool: the retained
			// keychain secret would remain under the old (possibly sensitive)
			// namespace with no safe cleanup provenance. Keep the metadata
			// authoritative and require re-login instead.
			if AccountID(providerID, Credentials{APIKey: apiKey}) != a.ID {
				a.APIKey = ""
				relogin = append(relogin, a)
				continue
			}
		} else {
			// A Volcengine API-only account is identified by the stored metadata
			// id matching the API-key-only derivation AND both optional keychain
			// fields being absent. Any present AK/SK material must be complete and
			// derive the same stored id; otherwise a formerly AK-bound account
			// could silently downgrade to API-only.
			apiOnlyID := AccountID(providerID, Credentials{APIKey: apiKey})
			accessKey, accessErr := s.keychainGetOptional(name, a.ID, keychainFieldAccessKey)
			secretKey, secretErr := s.keychainGetOptional(name, a.ID, keychainFieldSecretKey)
			if accessErr != nil || secretErr != nil {
				a.APIKey = ""
				relogin = append(relogin, a)
				continue
			}
			if a.ID == apiOnlyID && accessKey == "" && secretKey == "" {
				restored = append(restored, a)
				continue
			}
			cred := Credentials{APIKey: apiKey, AccessKey: accessKey, SecretKey: secretKey}
			if accessKey == "" || secretKey == "" || AccountID(providerID, cred) != a.ID {
				a.APIKey = ""
				relogin = append(relogin, a)
				continue
			}
			a.AccessKey = accessKey
			a.SecretKey = secretKey
		}
		restored = append(restored, a)
	}
	if len(restored) == 0 {
		// Nothing restorable: keep the metadata file as the only record of
		// which accounts exist; every one of them needs a fresh login.
		return Snapshot{Source: SourcePlural, ReloginNeeded: relogin}, nil
	}
	pool := Pool{Version: p.Version, Accounts: restored}
	if pool.Version == 0 {
		pool.Version = 1
	}
	if err := validatePool(providerID, pool); err != nil {
		return Snapshot{Source: SourcePlural}, fmt.Errorf("validate %s: %w", s.PoolPath(name), err)
	}
	pool = normalizePool(providerID, pool)
	if len(relogin) > 0 {
		// Partial: serve the restored accounts but keep the metadata file
		// intact so the missing accounts' labels/ids survive for re-login.
		return Snapshot{Pool: pool, Source: SourcePlural, ReloginNeeded: relogin}, nil
	}
	// Full restore: first atomically persist secretless keychain provenance, then
	// rewrite the pool as a plaintext file with the same atomic 0600 write as a
	// normal save. The marker lets an explicit later logout clean the retained
	// keychain copy without making pure file-mode histories touch keychain.
	// Both writes are side effects of a READ path (LoadSnapshot is called with
	// no lock): racing a concurrent locked save (login) would last-writer-wins
	// the whole pool file and drop the just-saved account. Grab the pool lock
	// non-blockingly; when contended, skip the rewrite entirely — the snapshot
	// is still served and a later uncontended read retries it (same shape as
	// the partial-restore path above).
	release, locked := s.tryPoolLock(name)
	if !locked {
		return Snapshot{Pool: pool, Source: SourcePlural}, nil
	}
	defer release()
	if err := s.writeRestoredKeychainMarker(name, pool); err != nil {
		return Snapshot{Source: SourcePlural}, err
	}
	data, err := json.MarshalIndent(pool, "", "  ")
	if err != nil {
		return Snapshot{Source: SourcePlural}, fmt.Errorf("marshal pool %s: %w", s.PoolPath(name), err)
	}
	if err := atomicWriteFile(s.PoolPath(name), data, 0o600); err != nil {
		return Snapshot{Source: SourcePlural}, fmt.Errorf("rewrite pool %s plaintext: %w", s.PoolPath(name), err)
	}
	return Snapshot{Pool: pool, Source: SourcePlural}, nil
}
