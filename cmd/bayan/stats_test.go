package main

import (
	"compress/gzip"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sleroq/bayan/internal/storage"
)

func TestStatsConfiguration(t *testing.T) {
	if srv, err := (environment{}).statsServer(t.Context(), nil); err != nil || srv != nil {
		t.Fatal("expected disabled stats")
	}
	for _, c := range []environment{
		{StatsKey: "key", StatsChatID: "1"},
		{StatsAddr: ":8080", StatsChatID: "1"},
		{StatsAddr: ":8080", StatsKey: "key"},
		{StatsAddr: ":8080", StatsKey: "key", StatsChatID: "invalid"},
	} {
		if _, err := c.statsServer(t.Context(), nil); err == nil {
			t.Error("accepted incomplete or invalid stats configuration")
		}
	}
}

func TestStatsAuthorization(t *testing.T) {
	h := statsHandler(nil, "secret", -10)
	for _, auth := range []string{"", "secret", "Basic secret", "Bearer wrong", "Bearer secret-extra"} {
		req := httptest.NewRequest(http.MethodGet, "/v1/bayan", nil)
		req.Header.Set("Authorization", auth)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || rec.Body.Len() != 0 {
			t.Errorf("auth %q: %d %s", auth, rec.Code, rec.Body.String())
		}
	}
}

func newStatsStore(t *testing.T) *storage.Storage {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stats.db")
	store, err := storage.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`insert into messages(id,chatId,userId,sentDate,isVideo,pHash,dHash) values
 (1,-10,42,current_timestamp,0,x'',x''), (2,-10,42,current_timestamp,1,x'',x''),
 (3,-10,42,current_timestamp,0,x'',x''), (1,-20,42,current_timestamp,1,x'',x''), (4,-20,42,current_timestamp,1,x'',x'');
 insert into bayan_events(chatId,messageId,userId,matchedMessageId,distance,createdAt,kind) values
 (-20,1,42,99,5,current_timestamp,'duplicate'),
 (-10,2,42,1,0,'2026-01-02T03:04:05+02:00','duplicate'),
 (-10,3,42,null,null,'2026-01-02T01:04:06Z','related');`)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestStatsSnapshot(t *testing.T) {
	h := statsHandler(newStatsStore(t), "secret", -10)
	for _, encoding := range []string{"gzip;q=0", "br, gzip"} {
		req := httptest.NewRequest(http.MethodGet, "/v1/bayan?chatId=-20", nil)
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("Accept-Encoding", encoding)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/x-ndjson" {
			t.Fatalf("unexpected response %d %v", rec.Code, rec.Header())
		}
		data := readStatsResponse(t, rec, encoding == "br, gzip")

		manifest, records, _ := strings.Cut(string(data), "\n")
		if !regexp.MustCompile(`^\{"source":"bayan","version":1,"chatId":-10,"generatedAt":"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z"\}$`).MatchString(manifest) {
			t.Fatalf("bad manifest %s", manifest)
		}
		const want = `{"messageId":1,"mediaType":"picture","match":null}
{"messageId":2,"mediaType":"video","match":{"kind":"duplicate","messageId":1,"distance":0,"detectedAt":"2026-01-02T01:04:05Z"}}
{"messageId":3,"mediaType":"picture","match":{"kind":"related","messageId":null,"distance":null,"detectedAt":"2026-01-02T01:04:06Z"}}
{"count":3}
`
		if records != want {
			t.Fatalf("got records:\n%s", records)
		}
	}
}

func readStatsResponse(t *testing.T, rec *httptest.ResponseRecorder, compressed bool) []byte {
	t.Helper()
	var body io.Reader = rec.Body
	if got := rec.Header().Get("Content-Encoding"); compressed {
		if got != "gzip" {
			t.Fatal("missing gzip encoding")
		}
		gz, err := gzip.NewReader(body)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = gz.Close() }()
		body = gz
	} else if got != "" {
		t.Fatalf("unexpected encoding %s", got)
	}
	data, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
