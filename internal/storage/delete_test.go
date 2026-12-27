package storage

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alikilicw/filecosystem-be/internal/config"
)

func fakeS3(t *testing.T, handler http.HandlerFunc) *Storage {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	// An IP endpoint would need path-style addressing; the bucket's name as a
	// subdomain of localhost resolves without it.
	endpoint := strings.Replace(server.URL, "127.0.0.1", "localhost", 1)
	s := New(config.S3Config{Region: "us-east-1", Bucket: "b", AccessKey: "a", SecretKey: "s", Endpoint: endpoint})
	return s
}

func TestDeletePrefixFollowsEveryPage(t *testing.T) {
	var deleted []string
	s := fakeS3(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			for _, part := range strings.Split(string(body), "<Key>")[1:] {
				deleted = append(deleted, part[:strings.Index(part, "</Key>")])
			}
			fmt.Fprint(w, `<DeleteResult></DeleteResult>`)
			return
		}
		if got := r.URL.Query().Get("prefix"); got != "sessions/x/" {
			t.Errorf("prefix = %q", got)
		}
		if r.URL.Query().Get("continuation-token") == "" {
			fmt.Fprint(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>n</NextContinuationToken><Contents><Key>sessions/x/1</Key></Contents></ListBucketResult>`)
			return
		}
		fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>sessions/x/2</Key></Contents></ListBucketResult>`)
	})
	if err := s.DeletePrefix(context.Background(), "sessions/x/"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(deleted, ",") != "sessions/x/1,sessions/x/2" {
		t.Errorf("deleted %v", deleted)
	}
}

func TestDeletePrefixReportsObjectsThatStayed(t *testing.T) {
	s := fakeS3(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		if r.Method == http.MethodPost {
			fmt.Fprint(w, `<DeleteResult><Error><Key>sessions/x/1</Key><Code>AccessDenied</Code><Message>no</Message></Error></DeleteResult>`)
			return
		}
		fmt.Fprint(w, `<ListBucketResult><Contents><Key>sessions/x/1</Key></Contents></ListBucketResult>`)
	})
	if err := s.DeletePrefix(context.Background(), "sessions/x/"); err == nil {
		t.Error("a failed delete was reported as success")
	}
}

func TestDeletePrefixRefusesAnythingButAFolder(t *testing.T) {
	s := fakeS3(t, func(http.ResponseWriter, *http.Request) { t.Error("the bucket was contacted") })
	for _, prefix := range []string{"", "/", "sessions"} {
		if err := s.DeletePrefix(context.Background(), prefix); err == nil {
			t.Errorf("prefix %q was accepted", prefix)
		}
	}
}

func TestUploadsAreKeptOutOfTheCDN(t *testing.T) {
	s := New(config.S3Config{Region: "us-east-1", Bucket: "b", AccessKey: "a", SecretKey: "s"})
	up, err := s.PresignPost(context.Background(), "uploads/a/b.png", "image/png", "", 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	policy, _ := base64.StdEncoding.DecodeString(up.Fields["policy"])
	if up.Fields["Cache-Control"] != CacheControl || !strings.Contains(string(policy), `{"Cache-Control":"`+CacheControl+`"}`) {
		t.Errorf("fields = %v, policy = %s", up.Fields, policy)
	}
}
