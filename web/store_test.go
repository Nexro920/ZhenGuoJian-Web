package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func strPtr(s string) *string { return &s }

func TestWebDiaryRingBufferAndClear(t *testing.T) {
	d := newWebDiary()
	for i := 0; i < 520; i++ {
		d.add("entry")
	}
	d.mu.Lock()
	count := len(d.entries)
	d.mu.Unlock()
	if count != 500 {
		t.Fatalf("expected diary memory cap 500, got %d", count)
	}
	snap := d.snapshot()
	if len(snap) < 500 {
		t.Fatalf("expected snapshot to include 500 entries, got %d", len(snap))
	}
	d.clearMemory()
	d.mu.Lock()
	afterClear := len(d.entries)
	d.mu.Unlock()
	if afterClear != 0 {
		t.Fatalf("expected 0 entries after clearMemory, got %d", afterClear)
	}
}

func TestLocalFileStoreAtomicWriteBackupAndRecovery(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	fs := newLocalFileStore(root)

	if err := fs.writeJSON("users.json", map[string]any{"v": 1}); err != nil {
		t.Fatalf("initial writeJSON failed: %v", err)
	}
	// Overwrite should rotate v1 to .bak and leave no .tmp.
	if err := fs.writeJSON("users.json", map[string]any{"v": 2}); err != nil {
		t.Fatalf("second writeJSON failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "users.json.tmp")); !os.IsNotExist(err) {
		t.Fatalf("expected .tmp file to be cleaned up")
	}
	if _, err := os.Stat(filepath.Join(root, "users.json.bak")); err != nil {
		t.Fatalf("expected .bak file to exist: %v", err)
	}

	// Corrupt primary file -> readJSON should transparently fall back to .bak (v1).
	if err := os.WriteFile(filepath.Join(root, "users.json"), []byte("{corrupt"), 0600); err != nil {
		t.Fatalf("corrupt primary failed: %v", err)
	}
	val, found, err := fs.readJSON("users.json")
	if err != nil || !found {
		t.Fatalf("expected fallback to .bak, got found=%v err=%v", found, err)
	}
	if m, ok := val.(map[string]any); !ok || intFromAny(m["v"]) != 1 {
		t.Fatalf("expected fallback value v=1, got %#v", val)
	}

	// Corrupt .bak as well -> readJSON should return error.
	if err := os.WriteFile(filepath.Join(root, "users.json.bak"), []byte("{also-corrupt"), 0600); err != nil {
		t.Fatalf("corrupt bak failed: %v", err)
	}
	if _, found, err := fs.readJSON("users.json"); !found || err == nil {
		t.Fatalf("expected error when both primary and bak are corrupt, got found=%v err=%v", found, err)
	}

	// Missing file -> found=false, err=nil.
	if _, found, err := fs.readJSON("nonexistent.json"); found || err != nil {
		t.Fatalf("expected found=false err=nil for missing file, got found=%v err=%v", found, err)
	}

	// Test ensureReady recovery from .new staging directory when root is missing.
	root2 := filepath.Join(t.TempDir(), "store2")
	fs2 := newLocalFileStore(root2)
	if err := fs2.writeToDir(root2+".new", "users.json", map[string]any{"recovered": "from_new"}); err != nil {
		t.Fatalf("seed .new failed: %v", err)
	}
	if !fs2.ensureReady() {
		t.Fatalf("expected ensureReady to recover from .new")
	}
	v2, found, err := fs2.readJSON("users.json")
	if err != nil || !found || v2.(map[string]any)["recovered"] != "from_new" {
		t.Fatalf("unexpected recovered content: %#v, err=%v", v2, err)
	}

	// Test ensureReady recovery from .old retired directory when root is missing.
	root3 := filepath.Join(t.TempDir(), "store3")
	fs3 := newLocalFileStore(root3)
	if err := fs3.writeToDir(root3+".old", "users.json.bak", map[string]any{"recovered": "from_old"}); err != nil {
		t.Fatalf("seed .old failed: %v", err)
	}
	if !fs3.ensureReady() {
		t.Fatalf("expected ensureReady to recover from .old")
	}
	v3, found, err := fs3.readJSON("users.json")
	if err != nil || !found || v3.(map[string]any)["recovered"] != "from_old" {
		t.Fatalf("unexpected recovered content from .old: %#v, err=%v", v3, err)
	}
}

func TestParseAndValidateProfilesEdgeCases(t *testing.T) {
	validSalt := "0123456789abcdef0123456789abcdef"
	validHash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	cases := []struct {
		name    string
		input   any
		wantErr bool
	}{
		{name: "empty list", input: []any{}, wantErr: true},
		{name: "missing admin", input: []any{map[string]any{"id": "u1", "name": "User", "admin": false}}, wantErr: true},
		{name: "non-default admin", input: []any{map[string]any{"id": "u1", "name": "User", "admin": true}}, wantErr: true},
		{name: "invalid id chars", input: []any{map[string]any{"id": "../bad", "name": "Bad", "admin": false}}, wantErr: true},
		{name: "unknown source", input: []any{map[string]any{"id": "default", "name": "Admin", "admin": true, "sources": []any{"no_such_source"}}}, wantErr: true},
		{name: "mismatched salt without hash", input: []any{map[string]any{"id": "default", "name": "Admin", "admin": true, "salt": validSalt}}, wantErr: true},
		{name: "bad salt format", input: []any{map[string]any{"id": "default", "name": "Admin", "admin": true, "salt": "short", "pinHash": validHash}}, wantErr: true},
		{name: "multi-user with unprotected admin", input: []any{
			map[string]any{"id": "default", "name": "Admin", "admin": true},
			map[string]any{"id": "guest", "name": "Guest", "admin": false, "sources": []any{"hongguo"}},
		}, wantErr: true},
		{name: "duplicate id", input: []any{
			map[string]any{"id": "default", "name": "Admin", "admin": true, "salt": validSalt, "pinHash": validHash},
			map[string]any{"id": "default", "name": "Admin2", "admin": true, "salt": validSalt, "pinHash": validHash},
		}, wantErr: true},
		{name: "valid multi-user with deduplicated sources", input: []any{
			map[string]any{"id": "default", "name": "Admin", "admin": true, "salt": validSalt, "pinHash": validHash},
			map[string]any{"id": "guest", "name": "Guest", "admin": false, "download": false, "sources": []any{"hongguo", "hongguo", "yeguo"}},
		}, wantErr: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			profs, err := parseAndValidateProfiles(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %s: %v", tc.name, err)
			}
			if len(profs) != 2 || len(profs[1].Sources) != 2 || profs[1].Download {
				t.Fatalf("unexpected parsed profiles: %#v", profs)
			}
		})
	}
}

func TestWebStoreMultiUserPermissionsPinAndLock(t *testing.T) {
	ws, err := openWebStore(t.TempDir(), newWebDiary())
	if err != nil {
		t.Fatalf("openWebStore failed: %v", err)
	}
	adminTok := "tok-admin"
	guestTok := "tok-guest"

	// Creating non-admin before admin has a PIN must fail.
	_, err = ws.saveProfile(adminTok, struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Sources  []string `json:"sources"`
		Download bool     `json:"download"`
		Pin      *string  `json:"pin"`
	}{Name: "Guest", Sources: []string{"hongguo"}, Download: false})
	if err == nil || !strings.Contains(err.Error(), "先为管理员设置密码") {
		t.Fatalf("expected admin PIN prerequisite error, got %v", err)
	}

	// Short PIN must fail.
	_, err = ws.saveProfile(adminTok, struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Sources  []string `json:"sources"`
		Download bool     `json:"download"`
		Pin      *string  `json:"pin"`
	}{ID: "default", Name: "管理员", Pin: strPtr("12")})
	if err == nil {
		t.Fatalf("expected short PIN error")
	}

	// Set admin PIN.
	_, err = ws.saveProfile(adminTok, struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Sources  []string `json:"sources"`
		Download bool     `json:"download"`
		Pin      *string  `json:"pin"`
	}{ID: "default", Name: "管理员", Pin: strPtr("admin123")})
	if err != nil {
		t.Fatalf("set admin PIN failed: %v", err)
	}

	// Create restricted non-admin user (only hongguo, no download, PIN protected).
	snap, err := ws.saveProfile(adminTok, struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Sources  []string `json:"sources"`
		Download bool     `json:"download"`
		Pin      *string  `json:"pin"`
	}{Name: "访客", Sources: []string{"hongguo"}, Download: false, Pin: strPtr("guest123")})
	if err != nil {
		t.Fatalf("create guest failed: %v", err)
	}

	var guestID string
	for _, p := range snap["profiles"].([]map[string]any) {
		if p["id"] != "default" {
			guestID = p["id"].(string)
		}
	}
	if guestID == "" {
		t.Fatalf("expected created guest profile ID")
	}

	// Clearing admin PIN while another user exists must fail.
	_, err = ws.saveProfile(adminTok, struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Sources  []string `json:"sources"`
		Download bool     `json:"download"`
		Pin      *string  `json:"pin"`
	}{ID: "default", Name: "管理员", Pin: strPtr("")})
	if err == nil || !strings.Contains(err.Error(), "不能取消管理员密码") {
		t.Fatalf("expected cannot clear admin PIN error, got %v", err)
	}

	// Switch guest session with wrong PIN -> fail; with right PIN -> succeed.
	if _, err := ws.switchProfile(guestTok, guestID, "wrong"); err == nil {
		t.Fatalf("expected wrong PIN to fail")
	}
	guestSnap, err := ws.switchProfile(guestTok, guestID, "guest123")
	if err != nil {
		t.Fatalf("switchProfile to guest failed: %v", err)
	}
	if guestSnap["canDownload"].(bool) {
		t.Fatalf("expected guest canDownload=false")
	}

	// Permission checks for guest.
	if err := ws.authorizeAction(guestTok, "hongguo", false, false); err != nil {
		t.Fatalf("guest should be allowed hongguo: %v", err)
	}
	if err := ws.authorizeAction(guestTok, "yeguo", false, false); err == nil {
		t.Fatalf("guest should NOT be allowed yeguo")
	}
	if err := ws.authorizeAction(guestTok, "hongguo", true, false); err == nil {
		t.Fatalf("guest should NOT be allowed download")
	}
	if err := ws.authorizeAction(guestTok, "", false, true); err == nil {
		t.Fatalf("guest should NOT be allowed admin action")
	}

	// Non-admin cannot change forceLogin or sourceSwitches or delete profiles or export backups.
	if _, err := ws.updateGlobalSettings(guestTok, map[string]any{"forceLogin": false}); err == nil {
		t.Fatalf("guest should not update forceLogin")
	}
	if _, err := ws.updateGlobalSettings(guestTok, map[string]any{"sourceSwitches": map[string]any{"hongguo": false}}); err == nil {
		t.Fatalf("guest should not update sourceSwitches")
	}
	if _, err := ws.deleteProfile(guestTok, guestID); err == nil {
		t.Fatalf("guest should not delete profiles")
	}
	if _, err := ws.exportBackup(guestTok); err == nil {
		t.Fatalf("guest should not export backup")
	}

	// Lock guest profile -> actions fail until unlocked.
	lockedSnap := ws.lockProfile(guestTok)
	if !lockedSnap["locked"].(bool) {
		t.Fatalf("expected locked=true after lockProfile")
	}
	if err := ws.authorizeAction(guestTok, "hongguo", false, false); err == nil {
		t.Fatalf("locked session must be denied")
	}

	// Rate-limit backoff after 5 consecutive PIN failures.
	ws.mu.Lock()
	ws.pinFailures = 4
	ws.pinRetryTime = time.Time{}
	ws.mu.Unlock()
	if _, err := ws.switchProfile(guestTok, guestID, "bad5"); err == nil {
		t.Fatalf("expected 5th wrong PIN to fail")
	}
	if _, err := ws.switchProfile(guestTok, guestID, "guest123"); err == nil || !strings.Contains(err.Error(), "尝试过多") {
		t.Fatalf("expected rate-limit error immediately after 5th failure, got %v", err)
	}
	// Reset backoff timer and verify correct PIN clears pinFailures.
	ws.mu.Lock()
	ws.pinRetryTime = time.Time{}
	ws.mu.Unlock()
	if _, err := ws.switchProfile(guestTok, guestID, "guest123"); err != nil {
		t.Fatalf("expected unlock after backoff cleared: %v", err)
	}
	ws.mu.Lock()
	failsAfterOK := ws.pinFailures
	ws.mu.Unlock()
	if failsAfterOK != 0 {
		t.Fatalf("expected pinFailures reset to 0, got %d", failsAfterOK)
	}

	// Admin cannot delete default, can delete guest, and guest session falls back to locked default.
	if _, err := ws.deleteProfile(adminTok, "default"); err == nil {
		t.Fatalf("expected error deleting default admin")
	}
	if _, err := ws.deleteProfile(adminTok, guestID); err != nil {
		t.Fatalf("deleteProfile guest failed: %v", err)
	}
	afterDelSnap := ws.stateSnapshot(guestTok)
	if afterDelSnap["profile"].(map[string]any)["id"] != "default" || !afterDelSnap["locked"].(bool) {
		t.Fatalf("expected deleted guest session to reset to locked default, got profile=%v locked=%v", afterDelSnap["profile"], afterDelSnap["locked"])
	}
}

func TestWebStoreSettingsHistoryFollowAndMetadata(t *testing.T) {
	ws, err := openWebStore(t.TempDir(), newWebDiary())
	if err != nil {
		t.Fatalf("openWebStore failed: %v", err)
	}
	tok := "tok-admin"

	// Global settings update.
	snap, err := ws.updateGlobalSettings(tok, map[string]any{
		"displayMode":        "pad",
		"themeMode":          "dark",
		"themeColor":         "teal",
		"followSystemColor":  true,
		"televisionKeyboard": true,
		"ignoredUpdate":      "1.0.99",
		"sourceSwitches":     map[string]any{"yeguo": false},
	})
	if err != nil {
		t.Fatalf("updateGlobalSettings failed: %v", err)
	}
	if snap["displayMode"] != "pad" || snap["themeMode"] != "dark" || snap["themeColor"] != "teal" || !snap["televisionKeyboard"].(bool) {
		t.Fatalf("global settings not persisted in snapshot: %#v", snap)
	}
	if err := ws.authorizeAction(tok, "yeguo", false, false); err == nil {
		t.Fatalf("disabled source yeguo should be denied")
	}

	// User settings update (source permission, playback merge, recentSearches dedup + clear).
	if _, err := ws.updateUserSettings(tok, map[string]any{"source": "yeguo"}); err == nil {
		t.Fatalf("expected error selecting disabled source")
	}
	snap, err = ws.updateUserSettings(tok, map[string]any{
		"source":              "hongguo",
		"playback":            map[string]any{"rate": 1.5},
		"downloadPreferences": map[string]any{"concurrency": 3},
		"rememberSearch":      "霸总",
	})
	if err != nil {
		t.Fatalf("updateUserSettings failed: %v", err)
	}
	snap, err = ws.updateUserSettings(tok, map[string]any{
		"playback":       map[string]any{"muted": true},
		"rememberSearch": "  霸总 ",
	})
	if err != nil {
		t.Fatalf("second updateUserSettings failed: %v", err)
	}
	pb := snap["playback"].(map[string]any)
	if pb["rate"] != 1.5 || pb["muted"] != true {
		t.Fatalf("expected merged playback prefs, got %#v", pb)
	}
	rs := snap["recentSearches"].([]string)
	if len(rs) != 1 || rs[0] != "霸总" {
		t.Fatalf("expected deduplicated recentSearches, got %#v", rs)
	}
	snap, err = ws.updateUserSettings(tok, map[string]any{"clearRecentSearches": true})
	if err != nil || len(snap["recentSearches"].([]string)) != 0 {
		t.Fatalf("expected cleared recentSearches, got %v err=%v", snap["recentSearches"], err)
	}

	// Follow, observe metadata update, mark read, save watch progress, delete history, unfollow batch.
	drama := map[string]any{
		"id":       "hg-100",
		"source":   "hongguo",
		"title":    "短剧",
		"episodes": 10,
	}
	if _, err := ws.toggleFollow(tok, drama, true); err != nil {
		t.Fatalf("toggleFollow failed: %v", err)
	}
	ws.observeDramaMetadata(map[string]any{
		"id":          "hg-100",
		"title":       "真剧名",
		"episodes":    15,
		"description": "简介",
		"tags":        []any{"甜宠"},
	}, "")
	snap = ws.stateSnapshot(tok)
	favs := snap["favorites"].([]map[string]any)
	if len(favs) != 1 || favs[0]["title"] != "真剧名" || intFromAny(favs[0]["episodes"]) != 15 {
		t.Fatalf("expected merged favorite metadata, got %#v", favs)
	}
	states := snap["followStates"].(map[string]followStateRecord)
	if states["hg-100"].KnownEpisodes != 15 || states["hg-100"].ReadEpisodes == nil || *states["hg-100"].ReadEpisodes != 10 {
		t.Fatalf("expected unread update 10/15, got %+v", states["hg-100"])
	}

	ws.markFollowRead(tok, "hg-100", 15)
	snap = ws.stateSnapshot(tok)
	states = snap["followStates"].(map[string]followStateRecord)
	if *states["hg-100"].ReadEpisodes != 15 {
		t.Fatalf("expected read episodes 15 after markFollowRead, got %+v", states["hg-100"])
	}

	// Save watch progress & delete history.
	if _, err := ws.saveWatchProgress(tok, map[string]any{
		"drama":   map[string]any{"id": "hg-100", "source": "hongguo", "episodes": 16},
		"episode": 2,
	}); err != nil {
		t.Fatalf("saveWatchProgress failed: %v", err)
	}
	snap, err = ws.deleteHistoryItems(tok, []string{"hg-100"})
	if err != nil || len(snap["history"].([]map[string]any)) != 0 {
		t.Fatalf("expected empty history after deleteHistoryItems, got %v err=%v", snap["history"], err)
	}
	snap, err = ws.unfollowBatch(tok, []string{"hg-100"})
	if err != nil || len(snap["favorites"].([]map[string]any)) != 0 {
		t.Fatalf("expected empty favorites after unfollowBatch, got %v err=%v", snap["favorites"], err)
	}
}

func TestWebStoreBackupSchema1RoundTripAndEmptyCollections(t *testing.T) {
	dir1 := t.TempDir()
	ws1, err := openWebStore(dir1, newWebDiary())
	if err != nil {
		t.Fatalf("openWebStore 1 failed: %v", err)
	}
	tok := "tok-admin"

	// Configure admin PIN + second user + global/user settings + history + favorite.
	if _, err := ws1.saveProfile(tok, struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Sources  []string `json:"sources"`
		Download bool     `json:"download"`
		Pin      *string  `json:"pin"`
	}{ID: "default", Name: "主管理员", Pin: strPtr("pin123")}); err != nil {
		t.Fatalf("set admin pin failed: %v", err)
	}
	snap, err := ws1.saveProfile(tok, struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Sources  []string `json:"sources"`
		Download bool     `json:"download"`
		Pin      *string  `json:"pin"`
	}{Name: "家人", Sources: []string{"hongguo"}, Download: true})
	if err != nil {
		t.Fatalf("create family profile failed: %v", err)
	}
	var familyID string
	for _, p := range snap["profiles"].([]map[string]any) {
		if p["id"] != "default" {
			familyID = p["id"].(string)
		}
	}

	if _, err := ws1.updateGlobalSettings(tok, map[string]any{
		"displayMode":         "television",
		"themeMode":           "dark",
		"themeColor":          "blue",
		"exportAfterDownload": true,
		"forceLogin":          true,
	}); err != nil {
		t.Fatalf("updateGlobalSettings failed: %v", err)
	}
	if _, err := ws1.updateUserSettings(tok, map[string]any{
		"rememberSearch": "短剧A",
		"playback":       map[string]any{"skipIntro": true},
	}); err != nil {
		t.Fatalf("updateUserSettings failed: %v", err)
	}
	if _, err := ws1.saveWatchProgress(tok, map[string]any{
		"drama":   map[string]any{"id": "d1", "source": "hongguo", "title": "剧1", "episodes": 20},
		"episode": 5,
	}); err != nil {
		t.Fatalf("saveWatchProgress failed: %v", err)
	}
	if _, err := ws1.toggleFollow(tok, map[string]any{"id": "d1", "source": "hongguo", "title": "剧1", "episodes": 20}, true); err != nil {
		t.Fatalf("toggleFollow failed: %v", err)
	}
	// Inject an orphan followState to verify exportBackup strips orphans.
	ws1.mu.Lock()
	ws1.libraries["default"].followStates["orphan-id"] = followStateRecord{KnownEpisodes: 3}
	ws1.mu.Unlock()

	backupBytes, err := ws1.exportBackup(tok)
	if err != nil {
		t.Fatalf("exportBackup failed: %v", err)
	}
	var exported map[string]any
	if err := json.Unmarshal(backupBytes, &exported); err != nil {
		t.Fatalf("unmarshal exported backup failed: %v", err)
	}
	if intFromAny(exported["schema"]) != 1 || exported["app"] != "zhenguojian" {
		t.Fatalf("unexpected backup header: schema=%v app=%v", exported["schema"], exported["app"])
	}
	defaultLib := exported["libraries"].(map[string]any)["default"].(map[string]any)
	if _, hasOrphan := defaultLib["followStates"].(map[string]any)["orphan-id"]; hasOrphan {
		t.Fatalf("expected orphan followState to be excluded from backup")
	}

	// Import into a brand new store instance.
	ws2, err := openWebStore(t.TempDir(), newWebDiary())
	if err != nil {
		t.Fatalf("openWebStore 2 failed: %v", err)
	}
	restoredSnap, err := ws2.importBackup(tok, backupBytes)
	if err != nil {
		t.Fatalf("importBackup failed: %v", err)
	}
	// Because imported admin is protected and forceLogin=true, fresh session after import is locked.
	if !restoredSnap["locked"].(bool) || !restoredSnap["forceLogin"].(bool) {
		t.Fatalf("expected locked=true forceLogin=true after restore, got locked=%v forceLogin=%v", restoredSnap["locked"], restoredSnap["forceLogin"])
	}
	// Unlock with imported admin PIN and verify all restored data.
	unlockedSnap, err := ws2.switchProfile(tok, "default", "pin123")
	if err != nil {
		t.Fatalf("unlock restored admin failed: %v", err)
	}
	if unlockedSnap["displayMode"] != "television" || unlockedSnap["themeColor"] != "blue" || !unlockedSnap["exportAfterDownload"].(bool) {
		t.Fatalf("restored global settings mismatch: %#v", unlockedSnap)
	}
	if len(unlockedSnap["profiles"].([]map[string]any)) != 2 {
		t.Fatalf("expected 2 restored profiles, got %d", len(unlockedSnap["profiles"].([]map[string]any)))
	}
	if len(unlockedSnap["history"].([]map[string]any)) != 1 || len(unlockedSnap["favorites"].([]map[string]any)) != 1 {
		t.Fatalf("expected 1 history and 1 favorite restored")
	}
	if ws2.libraries[familyID] == nil {
		t.Fatalf("expected family profile library to be initialized")
	}

	// Regression test: clearing all history and favorites must still export valid JSON arrays
	// that can be re-imported cleanly without failing schema: 1 validation.
	if _, err := ws2.deleteHistoryItems(tok, []string{"d1"}); err != nil {
		t.Fatalf("deleteHistoryItems failed: %v", err)
	}
	if _, err := ws2.unfollowBatch(tok, []string{"d1"}); err != nil {
		t.Fatalf("unfollowBatch failed: %v", err)
	}
	emptyBackup, err := ws2.exportBackup(tok)
	if err != nil {
		t.Fatalf("exportBackup after clearing history/favorites failed: %v", err)
	}
	ws3, err := openWebStore(t.TempDir(), newWebDiary())
	if err != nil {
		t.Fatalf("openWebStore 3 failed: %v", err)
	}
	if _, err := ws3.importBackup(tok, emptyBackup); err != nil {
		t.Fatalf("importBackup of cleared-collections backup failed: %v", err)
	}
}

func TestWebStoreImportBackupValidationErrors(t *testing.T) {
	ws, err := openWebStore(t.TempDir(), newWebDiary())
	if err != nil {
		t.Fatalf("openWebStore failed: %v", err)
	}
	tok := "tok-admin"

	if _, err := ws.importBackup(tok, bytes.Repeat([]byte("a"), (8<<20)+1)); err == nil {
		t.Fatalf("expected oversized backup error")
	}
	if _, err := ws.importBackup(tok, []byte("{bad-json")); err == nil {
		t.Fatalf("expected invalid json error")
	}
	if _, err := ws.importBackup(tok, []byte(`{"schema":2,"app":"zhenguojian"}`)); err == nil {
		t.Fatalf("expected unsupported schema error")
	}
	if _, err := ws.importBackup(tok, []byte(`{"schema":1,"app":"other"}`)); err == nil {
		t.Fatalf("expected unsupported app error")
	}
	if _, err := ws.importBackup(tok, []byte(`{"schema":1,"app":"zhenguojian","profiles":[{"id":"default","name":"Admin","admin":true}]}`)); err == nil {
		t.Fatalf("expected missing libraries error")
	}
	if _, err := ws.importBackup(tok, []byte(`{"schema":1,"app":"zhenguojian","profiles":[{"id":"default","name":"Admin","admin":true}],"libraries":{}}`)); err == nil {
		t.Fatalf("expected missing profile library error")
	}
	if _, err := ws.importBackup(tok, []byte(`{"schema":1,"app":"zhenguojian","profiles":[{"id":"default","name":"Admin","admin":true}],"libraries":{"default":{"history":"bad","favorites":[]}}}`)); err == nil {
		t.Fatalf("expected invalid history type error")
	}
}
