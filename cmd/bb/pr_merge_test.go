package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	api "github.com/bitbucket-cli/bb/pkg/bitbucket"
)

func TestParseMergeStrategy(t *testing.T) {
	if s, err := parseMergeStrategy("squash"); err != nil || s != "squash" {
		t.Errorf("parseMergeStrategy(squash) = %q, %v", s, err)
	}
	if _, err := parseMergeStrategy("sqaush"); err == nil {
		t.Error("expected an error for an unknown strategy")
	}
}

func TestRunPRMerge_StrategyAndMessage(t *testing.T) {
	defer func() {
		prNewAPIClient = api.NewClient
		prMergeStrategy = ""
		prMergeMessage = ""
		prMergeCmd.Flags().Set("close-source-branch", "false")
		prMergeCmd.Flags().Lookup("close-source-branch").Changed = false
	}()

	var body map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repositories/myws/myrepo/pullrequests/7/merge" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		json.NewDecoder(r.Body).Decode(&body)
		w.Write([]byte(`{}`))
	}))
	defer server.Close()

	prNewAPIClient = mockAPIClientFactory(server)
	prMergeStrategy = "squash"
	prMergeMessage = "Squashed"
	prMergeCmd.Flags().Set("close-source-branch", "false")

	if err := runPRMerge(prMergeCmd, []string{"myws/myrepo", "7"}); err != nil {
		t.Fatalf("runPRMerge: %v", err)
	}
	if body["merge_strategy"] != "squash" || body["message"] != "Squashed" || body["close_source_branch"] != false {
		t.Errorf("merge body = %v", body)
	}
}

func TestRunPRMerge_DefaultsOmitted(t *testing.T) {
	defer func() { prNewAPIClient = api.NewClient }()

	var body map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&body)
		w.Write([]byte(`{}`))
	}))
	defer server.Close()

	prNewAPIClient = mockAPIClientFactory(server)
	if err := runPRMerge(prMergeCmd, []string{"myws/myrepo", "7"}); err != nil {
		t.Fatalf("runPRMerge: %v", err)
	}
	for _, k := range []string{"merge_strategy", "message", "close_source_branch"} {
		if _, ok := body[k]; ok {
			t.Errorf("%s sent without its flag: %v", k, body)
		}
	}
}

func TestRunPRApprove_Remove(t *testing.T) {
	defer func() {
		prNewAPIClient = api.NewClient
		prApproveRemove = false
	}()

	var method string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method = r.Method
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	prNewAPIClient = mockAPIClientFactory(server)
	prApproveRemove = true
	if err := runPRApprove(prApproveCmd, []string{"myws/myrepo", "7"}); err != nil {
		t.Fatalf("runPRApprove: %v", err)
	}
	if method != http.MethodDelete {
		t.Errorf("method = %s, want DELETE", method)
	}
}

func TestRunPRCreate_DraftCloseSource(t *testing.T) {
	defer resetPRMocks()
	prTitle, prSource, prDest, prDraft, prCloseSource = "T", "feature", "main", true, true
	defer func() { prTitle, prSource, prDest, prDraft, prCloseSource = "", "", "", false, true }()

	var body map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			json.NewDecoder(r.Body).Decode(&body)
			w.WriteHeader(http.StatusCreated)
		}
		w.Write([]byte(`{"id": 1, "links": {"html": {"href": "x"}}}`))
	}))
	defer server.Close()

	prNewAPIClient = mockAPIClientFactory(server)
	if err := runPRCreate(prCreateCmd, []string{"myws/myrepo"}); err != nil {
		t.Fatalf("runPRCreate: %v", err)
	}
	if body["draft"] != true || body["close_source_branch"] != true {
		t.Errorf("create body = %v", body)
	}
}

func TestPRCreate_CloseSourceDefaultsTrue(t *testing.T) {
	f := prCreateCmd.Flags().Lookup("close-source-branch")
	if f == nil || f.DefValue != "true" {
		t.Fatalf("close-source-branch default = %v, want true", f)
	}
}

func TestRunPRCreate_DefaultClosesSourceBranch(t *testing.T) {
	defer resetPRMocks()
	oldTitle, oldSource, oldDest, oldCloseSource := prTitle, prSource, prDest, prCloseSource
	defer func() { prTitle, prSource, prDest, prCloseSource = oldTitle, oldSource, oldDest, oldCloseSource }()
	prTitle, prSource, prDest = "T", "feature", "main"
	if !prCloseSource {
		t.Fatal("close-source-branch should default to true")
	}

	var body map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode create request: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
		}
		_, _ = w.Write([]byte(`{"id": 1, "links": {"html": {"href": "x"}}}`))
	}))
	defer server.Close()

	prNewAPIClient = mockAPIClientFactory(server)
	if err := runPRCreate(prCreateCmd, []string{"myws/myrepo"}); err != nil {
		t.Fatalf("runPRCreate: %v", err)
	}
	if v, ok := body["close_source_branch"]; !ok || v != true {
		t.Errorf("close_source_branch = %v (present %v), want an explicit true", v, ok)
	}
}

func TestRunPRCreate_KeepSourceBranch(t *testing.T) {
	defer resetPRMocks()
	prTitle, prSource, prDest, prCloseSource = "T", "feature", "main", false
	defer func() { prTitle, prSource, prDest, prCloseSource = "", "", "", true }()

	var body map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			json.NewDecoder(r.Body).Decode(&body)
			w.WriteHeader(http.StatusCreated)
		}
		w.Write([]byte(`{"id": 1, "links": {"html": {"href": "x"}}}`))
	}))
	defer server.Close()

	prNewAPIClient = mockAPIClientFactory(server)
	if err := runPRCreate(prCreateCmd, []string{"myws/myrepo"}); err != nil {
		t.Fatalf("runPRCreate: %v", err)
	}
	if v, ok := body["close_source_branch"]; !ok || v != false {
		t.Errorf("close_source_branch = %v (present %v), want an explicit false", v, ok)
	}
}

func TestRunPRCreate_DefaultKeepsLongLivedSourceBranch(t *testing.T) {
	for _, tc := range []struct {
		source   string
		explicit bool
		want     bool
	}{
		{"develop", false, false},
		{"Main", false, false},
		{"feature/develop-thing", false, true},
		{"develop", true, true},
	} {
		t.Run(fmt.Sprintf("%s explicit=%v", tc.source, tc.explicit), func(t *testing.T) {
			defer resetPRMocks()
			oldTitle, oldSource, oldDest, oldCloseSource := prTitle, prSource, prDest, prCloseSource
			flag := prCreateCmd.Flags().Lookup("close-source-branch")
			defer func() {
				prTitle, prSource, prDest, prCloseSource = oldTitle, oldSource, oldDest, oldCloseSource
				flag.Changed = false
			}()
			prTitle, prSource, prDest, prCloseSource = "T", tc.source, "release", true
			flag.Changed = tc.explicit

			var body map[string]interface{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode create request: %v", err)
					}
					w.WriteHeader(http.StatusCreated)
				}
				_, _ = w.Write([]byte(`{"id": 1, "links": {"html": {"href": "x"}}}`))
			}))
			defer server.Close()

			prNewAPIClient = mockAPIClientFactory(server)
			if err := runPRCreate(prCreateCmd, []string{"myws/myrepo"}); err != nil {
				t.Fatalf("runPRCreate: %v", err)
			}
			if v, ok := body["close_source_branch"]; !ok || v != tc.want {
				t.Errorf("close_source_branch = %v (present %v), want %v", v, ok, tc.want)
			}
		})
	}
}
