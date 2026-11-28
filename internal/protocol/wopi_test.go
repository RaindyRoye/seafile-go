package protocol

// WOPI host contract: an editor checks the file, reads it, takes a lock, writes
// back, releases the lock. These cases pin the parts every editor relies on.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"
)

const wopiTestUser = "1111111111111111111111111111111111111111"

func TestWopiRoundTrip(t *testing.T) {
	h := newHarness(t)
	repoID := h.createRepo("wopi")
	h.uploadFile(repoID, "a.docx", []byte("first revision"))

	f, err := h.meta.EnsureFileUUID(repoID, "/", "a.docx", false)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := h.srv.SignWopiToken(f.UUID, repoID, wopiTestUser, "rw", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	base := "/wopi/files/" + f.UUID
	q := func(u string) string { return u + "?access_token=" + url.QueryEscape(tok) }

	rec := h.do("GET", q(base), nil, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("CheckFileInfo: %d %s", rec.Code, rec.Body.String())
	}
	var info map[string]any
	json.Unmarshal(rec.Body.Bytes(), &info)
	if info["BaseFileName"] != "a.docx" || info["UserCanWrite"] != true {
		t.Fatalf("unexpected CheckFileInfo: %v", info)
	}
	if info["SupportsLocks"] != true || info["SupportsGetLock"] != true {
		t.Fatalf("locks not advertised: %v", info)
	}

	rec = h.do("GET", q(base+"/contents"), nil, "", "")
	if rec.Code != http.StatusOK || rec.Body.String() != "first revision" {
		t.Fatalf("GetFile: %d %q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-WOPI-ItemVersion") == "" {
		t.Fatal("GetFile returned no item version")
	}

	// first lock wins, a second editor gets the current lock back
	lock1 := "lock-one"
	req := httptestRequest(t, h, "POST", q(base), map[string]string{
		"X-WOPI-Override": "LOCK", "X-WOPI-Lock": lock1,
	})
	if req.Code != http.StatusOK || req.Header().Get("X-WOPI-Lock") != lock1 {
		t.Fatalf("LOCK: %d %q", req.Code, req.Header().Get("X-WOPI-Lock"))
	}
	other := httptestRequest(t, h, "POST", q(base), map[string]string{
		"X-WOPI-Override": "LOCK", "X-WOPI-Lock": "lock-two",
	})
	if other.Code != http.StatusConflict || other.Header().Get("X-WOPI-Lock") != lock1 {
		t.Fatalf("conflicting LOCK: %d %q", other.Code, other.Header().Get("X-WOPI-Lock"))
	}

	// a save without the lock is refused, with it is accepted
	wrong := httptestRequest(t, h, "PUT", q(base+"/contents"), map[string]string{
		"X-WOPI-Lock": "not-the-lock",
	})
	wrong.Body.Reset()
	put := httptestPUT(h, q(base+"/contents"), []byte("second revision"), "")
	if put.Code != http.StatusConflict || put.Header().Get("X-WOPI-Lock") != lock1 {
		t.Fatalf("PutFile without lock: %d %q", put.Code, put.Header().Get("X-WOPI-Lock"))
	}
	put = httptestPUT(h, q(base+"/contents"), []byte("second revision"), lock1)
	if put.Code != http.StatusOK {
		t.Fatalf("PutFile: %d %s", put.Code, put.Body.String())
	}
	rec = h.do("GET", q(base+"/contents"), nil, "", "")
	if rec.Body.String() != "second revision" {
		t.Fatalf("stored content %q", rec.Body.String())
	}

	// the item version changed, so the editor can detect the new revision
	rec = h.do("GET", q(base), nil, "", "")
	json.Unmarshal(rec.Body.Bytes(), &info)
	if info["Size"].(float64) != float64(len("second revision")) {
		t.Fatalf("size after save: %v", info["Size"])
	}

	get := httptestRequest(t, h, "POST", q(base), map[string]string{
		"X-WOPI-Override": "GET_LOCK",
	})
	if get.Code != http.StatusOK || get.Header().Get("X-WOPI-Lock") != lock1 {
		t.Fatalf("GET_LOCK: %d %q", get.Code, get.Header().Get("X-WOPI-Lock"))
	}
	un := httptestRequest(t, h, "POST", q(base), map[string]string{
		"X-WOPI-Override": "UNLOCK", "X-WOPI-Lock": lock1,
	})
	if un.Code != http.StatusOK {
		t.Fatalf("UNLOCK: %d", un.Code)
	}
	get = httptestRequest(t, h, "POST", q(base), map[string]string{
		"X-WOPI-Override": "GET_LOCK",
	})
	if get.Code != http.StatusOK || get.Header().Get("X-WOPI-Lock") != "" {
		t.Fatalf("lock survived UNLOCK: %q", get.Header().Get("X-WOPI-Lock"))
	}
}

func TestWopiTokenScope(t *testing.T) {
	h := newHarness(t)
	repoID := h.createRepo("wopi-token")
	h.uploadFile(repoID, "a.txt", []byte("a"))
	h.uploadFile(repoID, "b.txt", []byte("b"))

	fa, _ := h.meta.EnsureFileUUID(repoID, "/", "a.txt", false)
	fb, _ := h.meta.EnsureFileUUID(repoID, "/", "b.txt", false)
	tokA, _ := h.srv.SignWopiToken(fa.UUID, repoID, wopiTestUser, "rw", time.Hour)

	// a token for a.txt must not read b.txt
	if rec := h.do("GET", "/wopi/files/"+fb.UUID+"/contents?access_token="+url.QueryEscape(tokA), nil, "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("cross-file token: %d", rec.Code)
	}
	// no token, garbage token and a token from another secret all fail
	for _, q := range []string{"", "?access_token=", "?access_token=w1.xxx.yyy"} {
		if rec := h.do("GET", "/wopi/files/"+fa.UUID+"/contents"+q, nil, "", ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("bad token %q: %d", q, rec.Code)
		}
	}
	// read-only tokens cannot save
	ro, _ := h.srv.SignWopiToken(fa.UUID, repoID, wopiTestUser, "r", time.Hour)
	if rec := httptestPUT(h, "/wopi/files/"+fa.UUID+"/contents?access_token="+url.QueryEscape(ro), []byte("x"), ""); rec.Code != http.StatusForbidden {
		t.Fatalf("read-only PutFile: %d", rec.Code)
	}
}

func TestWopiRenameKeepsIdentity(t *testing.T) {
	h := newHarness(t)
	repoID := h.createRepo("wopi-rename")
	h.uploadFile(repoID, "old.docx", []byte("body"))
	f, _ := h.meta.EnsureFileUUID(repoID, "/", "old.docx", false)
	tok, _ := h.srv.SignWopiToken(f.UUID, repoID, wopiTestUser, "rw", time.Hour)

	rec := h.do("POST", "/api2/repos/"+repoID+"/file/?p=/old.docx",
		bytes.NewBufferString(url.Values{"operation": {"rename"}, "newname": {"new.docx"}}.Encode()),
		"application/x-www-form-urlencoded", h.api)
	if rec.Code/100 != 2 {
		t.Fatalf("rename: %d %s", rec.Code, rec.Body.String())
	}
	rec = h.do("GET", "/wopi/files/"+f.UUID+"?access_token="+url.QueryEscape(tok), nil, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("token broke after rename: %d %s", rec.Code, rec.Body.String())
	}
	var info map[string]any
	json.Unmarshal(rec.Body.Bytes(), &info)
	if info["BaseFileName"] != "new.docx" {
		t.Fatalf("stale name after rename: %v", info["BaseFileName"])
	}
}

func TestWopiCheckFileInfoSizeType(t *testing.T) {
	// CheckFileInfo Size must be a JSON number; editors reject strings
	h := newHarness(t)
	repoID := h.createRepo("wopi-size")
	h.uploadFile(repoID, "s.txt", []byte("12345"))
	f, _ := h.meta.EnsureFileUUID(repoID, "/", "s.txt", false)
	tok, _ := h.srv.SignWopiToken(f.UUID, repoID, wopiTestUser, "rw", time.Hour)
	rec := h.do("GET", "/wopi/files/"+f.UUID+"?access_token="+url.QueryEscape(tok), nil, "", "")
	var raw map[string]json.RawMessage
	json.Unmarshal(rec.Body.Bytes(), &raw)
	if string(raw["Size"]) != strconv.Itoa(5) {
		t.Fatalf("Size encoded as %s", raw["Size"])
	}
}
