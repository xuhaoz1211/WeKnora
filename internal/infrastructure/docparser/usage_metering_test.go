package docparser

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/usage"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/stretchr/testify/require"
)

// usageMemoryRepository is the usage.Repository double shared by the metering
// tests in this package.
type usageMemoryRepository struct {
	mu        sync.Mutex
	events    []*usage.Event
	updates   map[string]usage.FinalUpdate
	createErr error
}

func newUsageMemoryRepository() *usageMemoryRepository {
	return &usageMemoryRepository{updates: make(map[string]usage.FinalUpdate)}
}

func (r *usageMemoryRepository) Create(_ context.Context, event *usage.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.createErr != nil {
		return r.createErr
	}
	copy := *event
	r.events = append(r.events, &copy)
	return nil
}

func (r *usageMemoryRepository) Finalize(_ context.Context, _ uint64, eventID string, update usage.FinalUpdate) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates[eventID] = update
	return nil
}

func (r *usageMemoryRepository) ListFinal(context.Context, uint64, time.Time, string, int) ([]*usage.Event, error) {
	return nil, nil
}

func (r *usageMemoryRepository) ListStaleStarted(context.Context, uint64, time.Time, int) ([]*usage.Event, error) {
	return nil, nil
}

func tenantContext(tenantID uint64) context.Context {
	return context.WithValue(context.Background(), types.TenantIDContextKey, tenantID)
}

func whitelistLocalhost(t *testing.T) {
	t.Helper()
	utils.SetSSRFWhitelistFromRaw("127.0.0.1,localhost")
	t.Cleanup(func() { utils.SetSSRFWhitelistFromRaw("") })
	t.Setenv("SSRF_WHITELIST", "127.0.0.1,localhost")
}

func TestWeKnoraCloudDocreaderRecordsOneEventPerParse(t *testing.T) {
	whitelistLocalhost(t)
	repo := newUsageMemoryRepository()
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reader") {
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"task_id":"task-1","status":"accepted"}`)
			return
		}
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"task_id":"task-1","status":"completed","result":{"markdown_content":"# parsed"}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	reader, err := NewWeKnoraCloudSignedDocumentReader("app", "key")
	require.NoError(t, err)
	reader.baseURL = server.URL

	result, err := reader.Read(tenantContext(7), &types.ReadRequest{
		FileName: "a.pdf", FileType: "pdf", FileContent: []byte("pdf bytes"),
	})
	require.NoError(t, err)
	require.NotNil(t, result)

	require.Len(t, repo.events, 1)
	event := repo.events[0]
	require.Equal(t, "docreader", event.Service)
	require.Equal(t, uint64(7), event.TenantID)
	require.EqualValues(t, 1, event.Metrics["documents"], "one document submitted is the only real request unit")
	update := repo.updates[event.EventID]
	require.Equal(t, usage.StatusCompleted, update.Status)
	require.False(t, update.UsageReported)
}

func TestWeKnoraCloudDocreaderRecordsFailedTask(t *testing.T) {
	whitelistLocalhost(t)
	repo := newUsageMemoryRepository()
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reader") {
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"task_id":"task-9","status":"accepted"}`)
			return
		}
		_, _ = io.WriteString(w, `{"task_id":"task-9","status":"failed","error":"layout crashed"}`)
	}))
	defer server.Close()

	reader, err := NewWeKnoraCloudSignedDocumentReader("app", "key")
	require.NoError(t, err)
	reader.baseURL = server.URL

	_, err = reader.Read(tenantContext(7), &types.ReadRequest{
		FileName: "a.pdf", FileType: "pdf", FileContent: []byte("pdf bytes"),
	})
	require.Error(t, err)

	require.Len(t, repo.events, 1)
	update := repo.updates[repo.events[0].EventID]
	require.Equal(t, usage.StatusFailed, update.Status)
	require.Equal(t, "task_failed", update.ErrorCode)
}

func TestWeKnoraCloudDocreaderSubmitErrorIsAFact(t *testing.T) {
	whitelistLocalhost(t)
	repo := newUsageMemoryRepository()
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "quota exceeded", http.StatusTooManyRequests)
	}))
	defer server.Close()

	reader, err := NewWeKnoraCloudSignedDocumentReader("app", "key")
	require.NoError(t, err)
	reader.baseURL = server.URL

	_, err = reader.Read(tenantContext(7), &types.ReadRequest{
		FileName: "a.pdf", FileType: "pdf", FileContent: []byte("pdf bytes"),
	})
	require.Error(t, err)

	require.Len(t, repo.events, 1)
	update := repo.updates[repo.events[0].EventID]
	require.Equal(t, usage.StatusFailed, update.Status)
	require.Equal(t, "http_429", update.ErrorCode)
}

func TestWeKnoraCloudDocreaderRegistrationFailureBlocksSubmit(t *testing.T) {
	whitelistLocalhost(t)
	repo := newUsageMemoryRepository()
	repo.createErr = errors.New("database unavailable")
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("paid docreader submit must not run when usage registration fails")
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	reader, err := NewWeKnoraCloudSignedDocumentReader("app", "key")
	require.NoError(t, err)
	reader.baseURL = server.URL

	_, err = reader.Read(tenantContext(7), &types.ReadRequest{
		FileName: "a.pdf", FileType: "pdf", FileContent: []byte("pdf bytes"),
	})
	require.ErrorContains(t, err, "register docreader usage")
	require.Empty(t, repo.events)
}

func TestPaddleOCRVLCloudRecordsOneEventPerJob(t *testing.T) {
	whitelistLocalhost(t)
	repo := newUsageMemoryRepository()
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	var baseURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			_, _ = io.WriteString(w, `{"data":{"jobId":"job-1"},"errorCode":0}`)
		case strings.HasSuffix(r.URL.Path, "/out.jsonl"):
			_, _ = io.WriteString(w, `{"result":{"layoutParsingResults":[{"markdown":{"text":"page one","images":{}}}]}}`)
		default: // poll
			_, _ = io.WriteString(w, `{"data":{"state":"done","extractProgress":{"totalPages":3,"extractedPages":3},"resultUrl":{"jsonUrl":"`+baseURL+`/out.jsonl"}}}`)
		}
	}))
	defer server.Close()
	baseURL = server.URL

	reader := NewPaddleOCRVLCloudReader(map[string]string{
		"paddleocr_vl_cloud_token":    "token",
		"paddleocr_vl_cloud_base_url": server.URL + "/api/v2/ocr/jobs",
	})

	result, err := reader.Read(tenantContext(7), &types.ReadRequest{
		FileName: "scan.pdf", FileType: "pdf", FileContent: []byte("scan bytes"),
	})
	require.NoError(t, err)
	require.NotNil(t, result)

	require.Len(t, repo.events, 1)
	event := repo.events[0]
	require.Equal(t, "ocr", event.Service)
	require.EqualValues(t, 1, event.Metrics["documents"])
	update := repo.updates[event.EventID]
	require.Equal(t, usage.StatusCompleted, update.Status)
	require.EqualValues(t, 3, update.Metrics["pages"], "vendor-reported page count is a real unit")
}

func TestPaddleOCRVLCloudRegistrationFailureBlocksSubmit(t *testing.T) {
	whitelistLocalhost(t)
	repo := newUsageMemoryRepository()
	repo.createErr = errors.New("database unavailable")
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("paid OCR submit must not run when usage registration fails")
	}))
	defer server.Close()

	reader := NewPaddleOCRVLCloudReader(map[string]string{
		"paddleocr_vl_cloud_token":    "token",
		"paddleocr_vl_cloud_base_url": server.URL + "/api/v2/ocr/jobs",
	})

	_, err := reader.Read(tenantContext(7), &types.ReadRequest{
		FileName: "scan.pdf", FileType: "pdf", FileContent: []byte("scan bytes"),
	})
	require.ErrorContains(t, err, "register OCR usage")
	require.Empty(t, repo.events)
}

func TestMinerUCloudRecordsOneEventPerBatch(t *testing.T) {
	whitelistLocalhost(t)
	repo := newUsageMemoryRepository()
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "data": map[string]any{
					"batch_id": "b1", "file_urls": []string{server.URL + "/upload"},
				},
			})
		case r.Method == http.MethodPut:
			_, _ = io.Copy(io.Discard, r.Body)
		case strings.HasPrefix(r.URL.Path, "/extract-results/batch/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "data": map[string]any{
					"extract_result": []map[string]string{{"state": "done", "full_zip_url": server.URL + "/zip/b1"}},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/zip/"):
			zipWriter := zip.NewWriter(w)
			file, err := zipWriter.Create("full.md")
			require.NoError(t, err)
			_, _ = file.Write([]byte("mineru cloud text"))
			require.NoError(t, zipWriter.Close())
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	reader := &MinerUCloudReader{
		apiKey: "key", baseURL: server.URL,
		timeout: time.Second, pollInterval: time.Millisecond,
	}
	result, err := reader.Read(tenantContext(7), &types.ReadRequest{
		FileName: "notes.docx", FileType: "docx", FileContent: []byte("docx bytes"),
	})
	require.NoError(t, err)
	require.NotNil(t, result)

	require.Len(t, repo.events, 1)
	event := repo.events[0]
	require.Equal(t, "docreader", event.Service)
	require.EqualValues(t, 1, event.Metrics["documents"])
	require.Equal(t, usage.StatusCompleted, repo.updates[event.EventID].Status)
}

func TestMinerUCloudRegistrationFailureBlocksUpload(t *testing.T) {
	whitelistLocalhost(t)
	repo := newUsageMemoryRepository()
	repo.createErr = errors.New("database unavailable")
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("paid MinerU upload must not run when usage registration fails")
	}))
	defer server.Close()

	reader := &MinerUCloudReader{
		apiKey: "key", baseURL: server.URL,
		timeout: time.Second, pollInterval: time.Millisecond,
	}
	_, err := reader.Read(tenantContext(7), &types.ReadRequest{
		FileName: "notes.docx", FileType: "docx", FileContent: []byte("docx bytes"),
	})
	require.ErrorContains(t, err, "register docreader usage")
	require.Empty(t, repo.events)
}
