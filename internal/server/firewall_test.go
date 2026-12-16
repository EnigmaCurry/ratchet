package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

func TestPodFirewallEndpointAndUpdatePod(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	vt := vault.New()
	hub := actor.NewEventHub()
	sb := newFakeSandbox()

	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		DataDir:              filepath.Join(tmp, "data"),
		BlobsDir:             filepath.Join(tmp, "blobs"),
		SandboxImage:         "ratchet-sandbox:latest",
		LLMDefaultModel:      "llm-default",
		DefaultContextTokens: 4096,
	}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Vault:           vt,
		Hub:             hub,
		Actor:           &fakeActor{st: st},
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	ctx := context.Background()
	owner, err := st.EnsureUser(ctx, "u-owner", "owner", model.UserRoleUser)
	if err != nil {
		t.Fatalf("EnsureUser owner: %v", err)
	}
	editor, err := st.EnsureUser(ctx, "u-editor", "editor", model.UserRoleUser)
	if err != nil {
		t.Fatalf("EnsureUser editor: %v", err)
	}
	viewer, err := st.EnsureUser(ctx, "u-viewer", "viewer", model.UserRoleUser)
	if err != nil {
		t.Fatalf("EnsureUser viewer: %v", err)
	}
	outsider, err := st.EnsureUser(ctx, "u-outsider", "outsider", model.UserRoleUser)
	if err != nil {
		t.Fatalf("EnsureUser outsider: %v", err)
	}

	pod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID:  owner.ID,
		CreatedBy:    owner.ID,
		Slug:         "netbox",
		DisplayName:  "Net Box",
		SandboxImage: "ratchet-sandbox:latest",
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if err := st.SetPodMember(ctx, pod.ID, editor.ID, model.PodRoleEditor); err != nil {
		t.Fatalf("SetPodMember editor: %v", err)
	}
	if err := st.SetPodMember(ctx, pod.ID, viewer.ID, model.PodRoleViewer); err != nil {
		t.Fatalf("SetPodMember viewer: %v", err)
	}

	doReq := func(user, method, path, body string, extraHdrs map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if user != "" {
			req.Header.Set("X-Forwarded-User", user)
		}
		for k, v := range extraHdrs {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	validStrictBody := `{"mode":"strict","allow_dns":false,"allow_rules":[{"cidr":"10.13.17.11","protocol":"tcp","port":3000,"comment":"Forgejo"}],"deny_rules":[{"protocol":"tcp","port":25,"comment":"SMTP"}]}`

	// 1. ACL & CSRF checks on PUT /api/pods/{podID}/firewall:
	if rec := doReq("", http.MethodPut, "/api/pods/"+pod.ID+"/firewall", validStrictBody, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
	}
	if rec := doReq(outsider.ID, http.MethodPut, "/api/pods/"+pod.ID+"/firewall", validStrictBody, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider status = %d, want 404", rec.Code)
	}
	if rec := doReq(viewer.ID, http.MethodPut, "/api/pods/"+pod.ID+"/firewall", validStrictBody, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("viewer status = %d, want 404", rec.Code)
	}
	if rec := doReq(editor.ID, http.MethodPut, "/api/pods/"+pod.ID+"/firewall", validStrictBody, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("editor status = %d, want 404 (owner-only)", rec.Code)
	}
	if rec := doReq(owner.ID, http.MethodPut, "/api/pods/"+pod.ID+"/firewall", validStrictBody, map[string]string{"Origin": "https://evil.example"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d, want 403", rec.Code)
	}

	// 2. Invalid policies rejected with 400 Bad Request before touching sandbox.
	for _, badBody := range []string{
		`{"mode":"open"}`,
		`{"mode":"standard","allow_rules":[{"cidr":"","protocol":"tcp","port":443}]}`,
		`{"mode":"standard","allow_rules":[{"cidr":"10.0.0.1/32; accept","protocol":"tcp","port":80}]}`,
		`{"mode":"standard","allow_rules":[{"cidr":"10.0.0.1/32","protocol":"icmp","port":8}]}`,
		`{"mode":"standard","deny_rules":[{"cidr":"","protocol":"any"}]}`,
	} {
		rec := doReq(owner.ID, http.MethodPut, "/api/pods/"+pod.ID+"/firewall", badBody, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad payload %s: status = %d, want 400 (%s)", badBody, rec.Code, rec.Body.String())
		}
	}
	sb.mu.Lock()
	if len(sb.firewallCalls) != 0 {
		t.Fatalf("ApplyPodFirewall must not be called on invalid policies, got %d calls", len(sb.firewallCalls))
	}
	sb.mu.Unlock()

	// 3. Encrypted Pod lock check (423 Locked while locked; preserves sealed env_json once unlocked).
	encPod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID:     owner.ID,
		CreatedBy:       owner.ID,
		Slug:            "secretfw",
		DisplayName:     "Secret FW",
		Encrypted:       true,
		AutoLockSeconds: 3600,
	})
	if err != nil {
		t.Fatalf("CreatePod encrypted: %v", err)
	}
	if rec := doReq(owner.ID, http.MethodPut, "/api/pods/"+encPod.ID+"/firewall", validStrictBody, nil); rec.Code != http.StatusLocked {
		t.Fatalf("locked PUT /firewall status = %d, want 423 (%s)", rec.Code, rec.Body.String())
	}
	if rec := doReq(owner.ID, http.MethodPut, "/api/pods/"+encPod.ID, `{"display_name":"Secret FW","egress_policy":{"mode":"offline"}}`, nil); rec.Code != http.StatusLocked {
		t.Fatalf("locked PUT /pods/{id} with egress_policy status = %d, want 423 (%s)", rec.Code, rec.Body.String())
	}

	vt.UnlockPodWithDEK(encPod, bytes.Repeat([]byte{0x55}, 32))
	if rec := doReq(owner.ID, http.MethodPut, "/api/pods/"+encPod.ID, `{"display_name":"Secret FW","env":{"SECRET_TOKEN":"keep-me"}}`, nil); rec.Code != http.StatusOK {
		t.Fatalf("seed encrypted env status = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(owner.ID, http.MethodPut, "/api/pods/"+encPod.ID+"/firewall", validStrictBody, nil); rec.Code != http.StatusOK {
		t.Fatalf("unlocked PUT /firewall status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	encAfter, err := st.GetPod(ctx, encPod.ID)
	if err != nil {
		t.Fatalf("GetPod encAfter: %v", err)
	}
	if encAfter.Env["SECRET_TOKEN"] != "keep-me" || encAfter.EgressPolicy == nil || encAfter.EgressPolicy.Mode != model.EgressModeStrict {
		t.Fatalf("encrypted Pod env or egress_policy corrupted: env=%+v policy=%+v", encAfter.Env, encAfter.EgressPolicy)
	}

	// 4. Applied outcomes: on_next_boot (sleeping), live (in-place reload), restarted (offline boundary).
	// 4a. Sleeping Pod -> on_next_boot
	sb.mu.Lock()
	sb.firewallCalls = nil
	sb.resetPods = nil
	sb.firewallLive = false
	sb.firewallNeedsReset = false
	sb.mu.Unlock()

	recBoot := doReq(owner.ID, http.MethodPut, "/api/pods/"+pod.ID+"/firewall", validStrictBody, nil)
	if recBoot.Code != http.StatusOK {
		t.Fatalf("PUT /firewall sleeping status = %d: %s", recBoot.Code, recBoot.Body.String())
	}
	var respBoot model.UpdatePodFirewallResponse
	if err := json.Unmarshal(recBoot.Body.Bytes(), &respBoot); err != nil {
		t.Fatalf("decode respBoot: %v", err)
	}
	if respBoot.Applied != "on_next_boot" || respBoot.EgressPolicy.Mode != model.EgressModeStrict || respBoot.EgressPolicy.AllowRules[0].CIDR != "10.13.17.11/32" {
		t.Fatalf("unexpected respBoot: %+v", respBoot)
	}

	// 4b. Running Pod staying in {standard, strict} -> live (zero ResetPodVM!)
	sb.mu.Lock()
	sb.firewallLive = true
	sb.firewallNeedsReset = false
	sb.resetPods = nil
	sb.mu.Unlock()

	recLive := doReq(owner.ID, http.MethodPut, "/api/pods/"+pod.ID+"/firewall", `{"mode":"standard","allow_rules":[{"cidr":"192.168.1.99/24","protocol":"udp","port":8000,"port_end":8099}]}`, nil)
	if recLive.Code != http.StatusOK {
		t.Fatalf("PUT /firewall live status = %d: %s", recLive.Code, recLive.Body.String())
	}
	var respLive model.UpdatePodFirewallResponse
	_ = json.Unmarshal(recLive.Body.Bytes(), &respLive)
	if respLive.Applied != "live" || respLive.EgressPolicy.AllowRules[0].CIDR != "192.168.1.0/24" {
		t.Fatalf("unexpected respLive: %+v", respLive)
	}
	sb.mu.Lock()
	if len(sb.resetPods) != 0 {
		t.Fatalf("live reload must NOT call ResetPodVM, got %v", sb.resetPods)
	}
	sb.mu.Unlock()

	// 4c. Running Pod crossing offline boundary -> restarted (calls ResetPodVM!)
	sb.mu.Lock()
	sb.firewallLive = false
	sb.firewallNeedsReset = true
	sb.resetPods = nil
	sb.mu.Unlock()

	recRestart := doReq(owner.ID, http.MethodPut, "/api/pods/"+pod.ID+"/firewall", `{"mode":"offline"}`, nil)
	if recRestart.Code != http.StatusOK {
		t.Fatalf("PUT /firewall offline status = %d: %s", recRestart.Code, recRestart.Body.String())
	}
	var respRestart model.UpdatePodFirewallResponse
	_ = json.Unmarshal(recRestart.Body.Bytes(), &respRestart)
	if respRestart.Applied != "restarted" || respRestart.EgressPolicy.Mode != model.EgressModeOffline {
		t.Fatalf("unexpected respRestart: %+v", respRestart)
	}
	sb.mu.Lock()
	if len(sb.resetPods) != 1 || sb.resetPods[0] != pod.ID {
		t.Fatalf("expected ResetPodVM(%q) on offline switch, got %v", pod.ID, sb.resetPods)
	}
	sb.mu.Unlock()

	// 5. Normal PUT /api/pods/{podID} omitting egress_policy preserves saved EgressPolicy!
	putNormal := doReq(owner.ID, http.MethodPut, "/api/pods/"+pod.ID, `{"display_name":"Net Box Renamed"}`, nil)
	if putNormal.Code != http.StatusOK {
		t.Fatalf("PUT normal status = %d: %s", putNormal.Code, putNormal.Body.String())
	}
	afterNormal, _ := st.GetPod(ctx, pod.ID)
	if afterNormal.DisplayName != "Net Box Renamed" || afterNormal.EgressPolicy == nil || afterNormal.EgressPolicy.Mode != model.EgressModeOffline {
		t.Fatalf("PUT omitting egress_policy clobbered EgressPolicy: %+v", afterNormal)
	}

	// Explicit egress_policy on PUT /api/pods/{podID} validates & applies cleanly.
	if rec := doReq(owner.ID, http.MethodPut, "/api/pods/"+pod.ID, `{"display_name":"Net Box","egress_policy":{"mode":"bogus"}}`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT invalid egress_policy status = %d, want 400", rec.Code)
	}
	sb.mu.Lock()
	sb.resetPods = nil
	sb.firewallNeedsReset = true
	sb.mu.Unlock()
	if rec := doReq(owner.ID, http.MethodPut, "/api/pods/"+pod.ID, `{"display_name":"Net Box","egress_policy":{"mode":"standard"}}`, nil); rec.Code != http.StatusOK {
		t.Fatalf("PUT valid egress_policy status = %d: %s", rec.Code, rec.Body.String())
	}
	afterExplicit, _ := st.GetPod(ctx, pod.ID)
	if afterExplicit.EgressPolicy == nil || afterExplicit.EgressPolicy.Mode != model.EgressModeStandard {
		t.Fatalf("after explicit PUT EgressPolicy = %#v", afterExplicit.EgressPolicy)
	}
	sb.mu.Lock()
	if len(sb.resetPods) != 1 || sb.resetPods[0] != pod.ID {
		t.Fatalf("expected PUT egress_policy crossing offline->standard to ResetPodVM(%q), got %v", pod.ID, sb.resetPods)
	}
	sb.mu.Unlock()

	// 6. Rollback on runtime apply failure (ApplyPodFirewall / ResetPodVM returning error):
	//    6a. PUT /api/pods/{podID}/firewall returns 500 AND rolls back pods.egress_policy to previous standard mode!
	sb.mu.Lock()
	sb.firewallNeedsReset = false
	sb.firewallLive = false
	sb.firewallErr = errors.New("nft reload failed")
	sb.mu.Unlock()

	recFailFw := doReq(owner.ID, http.MethodPut, "/api/pods/"+pod.ID+"/firewall", `{"mode":"strict","allow_dns":false}`, nil)
	if recFailFw.Code != http.StatusInternalServerError {
		t.Fatalf("PUT /firewall with ApplyPodFirewall error status = %d, want 500 (%s)", recFailFw.Code, recFailFw.Body.String())
	}
	afterFailFw, err := st.GetPod(ctx, pod.ID)
	if err != nil {
		t.Fatalf("GetPod afterFailFw: %v", err)
	}
	if afterFailFw.EgressPolicy == nil || afterFailFw.EgressPolicy.Mode != model.EgressModeStandard {
		t.Fatalf("expected PUT /firewall failure to roll back EgressPolicy to standard, got %#v", afterFailFw.EgressPolicy)
	}

	//    6b. PUT /api/pods/{podID} with egress_policy returns 500 AND rolls back pods.egress_policy
	//        (including on an unlocked encrypted Pod without corrupting sealed env_json!),
	//        and a subsequent retry once ApplyPodFirewall recovers succeeds cleanly!
	recFailPut := doReq(owner.ID, http.MethodPut, "/api/pods/"+encPod.ID, `{"display_name":"Secret FW","egress_policy":{"mode":"offline"}}`, nil)
	if recFailPut.Code != http.StatusInternalServerError {
		t.Fatalf("PUT /pods/{id} with ApplyPodFirewall error status = %d, want 500 (%s)", recFailPut.Code, recFailPut.Body.String())
	}
	encRolledBack, err := st.GetPod(ctx, encPod.ID)
	if err != nil {
		t.Fatalf("GetPod encRolledBack: %v", err)
	}
	if encRolledBack.EgressPolicy == nil || encRolledBack.EgressPolicy.Mode != model.EgressModeStrict {
		t.Fatalf("expected PUT /pods/{id} failure to roll back EgressPolicy to strict, got %#v", encRolledBack.EgressPolicy)
	}
	if encRolledBack.Env["SECRET_TOKEN"] != "keep-me" {
		t.Fatalf("encrypted env corrupted after firewall rollback: %+v", encRolledBack.Env)
	}

	//    6c. ResetPodVM failure on offline transition also rolls back pods.egress_policy, and retry succeeds:
	sb.mu.Lock()
	sb.firewallErr = nil
	sb.firewallNeedsReset = true
	sb.resetErr = errors.New("docker container stop timeout")
	sb.mu.Unlock()

	recFailReset := doReq(owner.ID, http.MethodPut, "/api/pods/"+pod.ID, `{"display_name":"Net Box","egress_policy":{"mode":"offline"}}`, nil)
	if recFailReset.Code != http.StatusInternalServerError {
		t.Fatalf("PUT /pods/{id} with ResetPodVM error status = %d, want 500 (%s)", recFailReset.Code, recFailReset.Body.String())
	}
	afterFailReset, _ := st.GetPod(ctx, pod.ID)
	if afterFailReset.EgressPolicy == nil || afterFailReset.EgressPolicy.Mode != model.EgressModeStandard {
		t.Fatalf("expected ResetPodVM failure to roll back EgressPolicy to standard, got %#v", afterFailReset.EgressPolicy)
	}

	sb.mu.Lock()
	sb.resetErr = nil
	sb.resetPods = nil
	sb.mu.Unlock()

	recRetry := doReq(owner.ID, http.MethodPut, "/api/pods/"+pod.ID, `{"display_name":"Net Box","egress_policy":{"mode":"offline"}}`, nil)
	if recRetry.Code != http.StatusOK {
		t.Fatalf("PUT /pods/{id} retry after recovery status = %d: %s", recRetry.Code, recRetry.Body.String())
	}
	afterRetry, _ := st.GetPod(ctx, pod.ID)
	if afterRetry.EgressPolicy == nil || afterRetry.EgressPolicy.Mode != model.EgressModeOffline {
		t.Fatalf("after retry EgressPolicy = %#v, want offline", afterRetry.EgressPolicy)
	}
}

func TestPodArchiveEgressPolicyRoundTripAndValidation(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Forwarded-User",
		DataDir:              filepath.Join(tmp, "data"),
		BlobsDir:             filepath.Join(tmp, "blobs"),
		LLMDefaultModel:      "llm-default",
		DefaultContextTokens: 4096,
	}
	sb := newFakeSandbox()
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Actor:           &fakeActor{st: st},
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	do := func(method, path string, body []byte, contentType string) *httptest.ResponseRecorder {
		t.Helper()
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	ctx := context.Background()
	owner, err := st.EnsureUser(ctx, "ryan@rymcg.tech", "ryan@rymcg.tech", model.UserRoleAdmin)
	if err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	allowDNSFalse := false
	wantPol := &model.PodEgressPolicy{
		Mode:     model.EgressModeStrict,
		AllowDNS: &allowDNSFalse,
		AllowRules: []model.EgressRule{
			{CIDR: "10.13.17.11/32", Protocol: model.EgressProtoTCP, Port: 3000, Comment: "Forgejo"},
		},
		DenyRules: []model.EgressRule{
			{Protocol: model.EgressProtoTCP, Port: 25, Comment: "SMTP"},
		},
	}
	srcPod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID:  owner.ID,
		CreatedBy:    owner.ID,
		Slug:         "fwsrc",
		DisplayName:  "FW Source",
		EgressPolicy: wantPol,
	})
	if err != nil {
		t.Fatalf("CreatePod srcPod: %v", err)
	}

	expRec := do(http.MethodGet, "/api/pods/"+srcPod.ID+"/workspace/export", nil, "")
	if expRec.Code != http.StatusOK {
		t.Fatalf("export status = %d: %s", expRec.Code, expRec.Body.String())
	}
	archiveBytes := append([]byte(nil), expRec.Body.Bytes()...)

	var archiveFiles map[string][]byte
	if err := json.Unmarshal(archiveBytes, &archiveFiles); err != nil {
		t.Fatalf("decode archive map: %v", err)
	}
	manifestBytes := archiveFiles["/workspace/.ratchet-pod-archive.json"]
	if len(manifestBytes) == 0 {
		t.Fatal("expected /workspace/.ratchet-pod-archive.json in exported archive")
	}

	dstPod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID: owner.ID,
		CreatedBy:   owner.ID,
		Slug:        "fwdst",
		DisplayName: "FW Dest",
	})
	if err != nil {
		t.Fatalf("CreatePod dstPod: %v", err)
	}

	impRec := do(http.MethodPost, "/api/pods/"+dstPod.ID+"/workspace/import", archiveBytes, "application/x-7z-compressed")
	if impRec.Code != http.StatusOK {
		t.Fatalf("import status = %d: %s", impRec.Code, impRec.Body.String())
	}
	restoredDst, err := st.GetPod(ctx, dstPod.ID)
	if err != nil {
		t.Fatalf("GetPod dstPod: %v", err)
	}
	if !reflect.DeepEqual(restoredDst.EgressPolicy, wantPol) {
		t.Fatalf("restored EgressPolicy =\n%#v\nwant:\n%#v", restoredDst.EgressPolicy, wantPol)
	}
	sb.mu.Lock()
	gotResets := append([]string(nil), sb.resetPods...)
	sb.mu.Unlock()
	if len(gotResets) != 1 || gotResets[0] != dstPod.ID {
		t.Fatalf("expected handleImportWorkspace to ResetPodVM(%q) after restoring EgressPolicy, got %v", dstPod.ID, gotResets)
	}

	// Tampered archive manifest with injected/invalid egress_policy is rejected with 400 and rolled back.
	tamperedPod, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID: owner.ID,
		CreatedBy:   owner.ID,
		Slug:        "fwtampered",
		DisplayName: "FW Tampered",
	})
	if err != nil {
		t.Fatalf("CreatePod tamperedPod: %v", err)
	}
	var rawManifest map[string]any
	if err := json.Unmarshal(manifestBytes, &rawManifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	podMeta, _ := rawManifest["pod"].(map[string]any)
	podMeta["egress_policy"] = map[string]any{
		"mode": "standard",
		"allow_rules": []map[string]any{
			{"cidr": "10.0.0.1/32; accept; #", "protocol": "tcp", "port": 80},
		},
	}
	badManifestBytes, _ := json.Marshal(rawManifest)
	badArchiveBytes, _ := json.Marshal(map[string][]byte{
		"/workspace/.ratchet-pod-archive.json": badManifestBytes,
	})

	badImpRec := do(http.MethodPost, "/api/pods/"+tamperedPod.ID+"/workspace/import?rollback_on_error=1", badArchiveBytes, "application/x-7z-compressed")
	if badImpRec.Code != http.StatusBadRequest {
		t.Fatalf("tampered import status = %d, want 400: %s", badImpRec.Code, badImpRec.Body.String())
	}
	if _, err := st.GetPod(ctx, tamperedPod.ID); err == nil {
		t.Fatal("expected tampered Pod to be rolled back on 400")
	}
}
