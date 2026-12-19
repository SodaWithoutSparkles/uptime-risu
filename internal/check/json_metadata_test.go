package check

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// checkClassAllowingMetadata asserts the class and the OK invariant without
// requiring an empty metadata map. checkClass additionally pins "no metadata in
// Phase 1", which no longer holds once extraction is independent of the
// verdict (§5.5): a failing check can still carry the body's values.
func checkClassAllowingMetadata(t *testing.T, o Outcome, want model.ResultClass) {
	t.Helper()
	if o.Class != want {
		t.Fatalf("Class = %q, want %q (err %q)", o.Class, want, o.Err)
	}
	if wantOK := want == model.ResultOK; o.OK != wantOK {
		t.Fatalf("OK = %v with class %q, want %v", o.OK, want, wantOK)
	}
	if o.Metadata == nil {
		t.Fatal("Metadata is nil; it must always be a non-nil map")
	}
}

// TestJSONMetadataScalars covers §5.5's extraction contract: top-level string,
// number and boolean values are copied; nulls and compound values are skipped
// with a diagnostic rather than failing the extraction.
func TestJSONMetadataScalars(t *testing.T) {
	src := `{"s":"value","n":12,"b":false,"nil":null,"obj":{"x":1},"arr":[1,2]}`
	md, warning := jsonMetadata([]byte(src))

	want := map[string]any{
		"s": "value",
		"n": json.Number("12"),
		"b": false,
	}
	if !reflect.DeepEqual(md, want) {
		t.Fatalf("metadata = %#v, want %#v", md, want)
	}
	if warning != WarningJSONMetadataPartial {
		t.Errorf("warning = %q, want %q: null and compound values are skipped", warning, WarningJSONMetadataPartial)
	}
}

// TestJSONMetadataNumbersPreservePrecision is the regression for decoding
// through float64: 9007199254740993 is not representable as a float64 and would
// silently change value.
func TestJSONMetadataNumbersPreservePrecision(t *testing.T) {
	md, warning := jsonMetadata([]byte(`{"big":9007199254740993,"ratio":1.2500}`))
	if warning != "" {
		t.Fatalf("warning = %q, want none", warning)
	}
	if got := md["big"]; got != json.Number("9007199254740993") {
		t.Errorf("big = %#v, want json.Number(\"9007199254740993\")", got)
	}
	if got := md["ratio"]; got != json.Number("1.2500") {
		t.Errorf("ratio = %#v, want the literal json.Number(\"1.2500\")", got)
	}

	encoded, err := json.Marshal(md)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	if string(encoded) != `{"big":9007199254740993,"ratio":1.2500}` {
		t.Errorf("encoded metadata = %s, want the exact numbers preserved", encoded)
	}
}

// TestJSONMetadataKeyCap covers the 32-key cap, applied before storage.
func TestJSONMetadataKeyCap(t *testing.T) {
	obj := make(map[string]any, 40)
	for i := 0; i < 40; i++ {
		obj[fmt.Sprintf("k%02d", i)] = i
	}
	src, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal source object: %v", err)
	}

	md, warning := jsonMetadata(src)
	if len(md) != 32 {
		t.Fatalf("metadata has %d keys, want 32", len(md))
	}
	if _, ok := md["k31"]; !ok {
		t.Errorf("metadata is missing k31; the first 32 sorted keys must survive")
	}
	if _, ok := md["k32"]; ok {
		t.Errorf("metadata holds k32; the 32-key cap was not applied")
	}
	if warning != WarningJSONMetadataPartial {
		t.Errorf("warning = %q, want %q", warning, WarningJSONMetadataPartial)
	}
}

// TestJSONMetadataValueCap covers the 1 KiB encoded-value cap: an oversize
// value is dropped, not stored truncated, and the rest of the object survives.
func TestJSONMetadataValueCap(t *testing.T) {
	src := fmt.Sprintf(`{"big":%q,"small":true}`, strings.Repeat("a", 1100))
	md, warning := jsonMetadata([]byte(src))

	if _, ok := md["big"]; ok {
		t.Error("big value survived; a value over 1 KiB must be dropped")
	}
	if md["small"] != true {
		t.Errorf("small = %#v, want true: one oversize value must not drop the object", md["small"])
	}
	if warning != WarningJSONMetadataPartial {
		t.Errorf("warning = %q, want %q", warning, WarningJSONMetadataPartial)
	}
}

// TestJSONMetadataTotalCap covers the 8 KiB total cap. Each value is below the
// 1 KiB per-value limit, so only the aggregate budget can stop the map.
func TestJSONMetadataTotalCap(t *testing.T) {
	obj := make(map[string]any, 32)
	for i := 0; i < 32; i++ {
		obj[fmt.Sprintf("k%02d", i)] = strings.Repeat("x", 900)
	}
	src, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal source object: %v", err)
	}

	md, warning := jsonMetadata(src)
	if warning != WarningJSONMetadataPartial {
		t.Errorf("warning = %q, want %q", warning, WarningJSONMetadataPartial)
	}
	if len(md) == 0 {
		t.Fatal("metadata is empty; the total cap must still keep the keys that fit")
	}
	encoded, err := json.Marshal(md)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	if len(encoded) > metadataJSONTotalLimit {
		t.Errorf("encoded metadata is %d bytes, want at most %d", len(encoded), metadataJSONTotalLimit)
	}
}

// TestJSONMetadataDeterministicOrder covers the deterministic serialisation
// rule: the same object in a different key order encodes identically.
func TestJSONMetadataDeterministicOrder(t *testing.T) {
	md, warning := jsonMetadata([]byte(`{"c":3,"a":1,"b":2}`))
	if warning != "" {
		t.Fatalf("warning = %q, want none", warning)
	}
	encoded, err := json.Marshal(md)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	if string(encoded) != `{"a":1,"b":2,"c":3}` {
		t.Errorf("encoded metadata = %s, want sorted key order", encoded)
	}
}

// TestJSONMetadataInvalid covers every way an input can fail to be exactly one
// complete JSON object: the result is no metadata and one diagnostic, never a
// health change (the checker owns that invariant).
func TestJSONMetadataInvalid(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{name: "empty", src: ""},
		{name: "not json", src: "all systems nominal"},
		{name: "truncated object", src: `{"a":1`},
		{name: "truncated value", src: `{"a":`},
		{name: "malformed", src: `{"a":1,}`},
		{name: "duplicate key", src: `{"a":1,"a":2}`},
		{name: "duplicate key at top level", src: `{"a":1,"b":2,"a":3}`},
		{name: "duplicate key in nested object", src: `{"outer":{"a":1,"a":2}}`},
		{name: "duplicate key deep in nested object", src: `{"outer":{"inner":{"a":1,"a":2}}}`},
		{name: "duplicate key in array element", src: `{"arr":[{"a":1,"a":2}]}`},
		{name: "duplicate key in array element object", src: `{"arr":[{"ok":true},{"a":1,"a":2}]}`},
		{name: "two objects", src: `{"a":1}{"b":2}`},
		{name: "trailing data", src: `{"a":1} trailing`},
		{name: "array", src: `[1,2]`},
		{name: "null", src: `null`},
		{name: "string", src: `"ok"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			md, warning := jsonMetadata([]byte(tc.src))
			if warning != WarningJSONMetadataInvalid {
				t.Errorf("warning = %q, want %q", warning, WarningJSONMetadataInvalid)
			}
			if len(md) != 0 {
				t.Errorf("metadata = %#v, want empty on an invalid object", md)
			}
		})
	}
}

// TestJSONMetadataRepeatedKeyAcrossObjects: the duplicate rule is per object,
// per depth. The same key in two sibling objects is ordinary JSON, not a
// duplicate, so it must not invalidate the document.
func TestJSONMetadataRepeatedKeyAcrossObjects(t *testing.T) {
	src := `{"first":{"a":1},"second":{"a":2},"arr":[{"a":3},{"a":4}]}`
	md, warning := jsonMetadata([]byte(src))
	if warning != WarningJSONMetadataPartial {
		t.Fatalf("warning = %q, want %q: every value is compound and skipped", warning, WarningJSONMetadataPartial)
	}
	if len(md) != 0 {
		t.Errorf("metadata = %#v, want empty: compound values are not flattened", md)
	}
}

// TestJSONMetadataDuplicateKeyWarningShape pins that a nested duplicate uses the
// invalid warning, not the partial one: no value from the document is recorded.
func TestJSONMetadataNestedDuplicateRecordsNoKeys(t *testing.T) {
	for _, src := range []string{
		`{"a":1,"outer":{"b":2,"b":3}}`,
		`{"a":1,"arr":[{"b":2,"b":3}]}`,
	} {
		md, warning := jsonMetadata([]byte(src))
		if warning != WarningJSONMetadataInvalid {
			t.Errorf("jsonMetadata(%s) warning = %q, want %q", src, warning, WarningJSONMetadataInvalid)
		}
		if len(md) != 0 {
			t.Errorf("jsonMetadata(%s) = %#v, want no keys from an invalid document", src, md)
		}
	}
}

// TestHTTP_JSONMetadata covers the HTTP wiring: the response body is parsed,
// the metadata is populated, and a key named state is data, not health.
func TestHTTP_JSONMetadata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"state":"down","ok":true,"load":1.5}`)
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate: true,
		URL:          srv.URL,
		Timeout:      testTimeout,
		JSONMetadata: true,
	})
	if !o.OK || o.Class != model.ResultOK {
		t.Fatalf("OK = %v class = %q, want a healthy check: metadata must not change health", o.OK, o.Class)
	}
	if o.Warning != "" {
		t.Errorf("Warning = %q, want none", o.Warning)
	}
	if got := o.Metadata["state"]; got != "down" {
		t.Errorf("metadata[state] = %#v, want the body's value: a metadata key never changes health", got)
	}
	if got := o.Metadata["ok"]; got != true {
		t.Errorf("metadata[ok] = %#v, want true", got)
	}
	if got := o.Metadata["load"]; got != json.Number("1.5") {
		t.Errorf("metadata[load] = %#v, want json.Number(\"1.5\")", got)
	}
}

// TestHTTP_JSONMetadataInvalidBody covers the failure path: an unparsable body
// is a warning with no metadata, and the check is still OK on its assertions.
func TestHTTP_JSONMetadataInvalidBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"state":`)
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate: true,
		URL:          srv.URL,
		Timeout:      testTimeout,
		JSONMetadata: true,
	})
	if !o.OK || o.Class != model.ResultOK {
		t.Fatalf("OK = %v class = %q, want a healthy check: extraction failure is not a health failure", o.OK, o.Class)
	}
	if len(o.Metadata) != 0 {
		t.Errorf("Metadata = %#v, want empty", o.Metadata)
	}
	if o.Warning != WarningJSONMetadataInvalid {
		t.Errorf("Warning = %q, want %q", o.Warning, WarningJSONMetadataInvalid)
	}
}

func TestHTTP_JSONMetadataShortRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			w.Header().Set("Content-Length", "128")
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"ok":false}`)
			return
		}
		w.Header().Set("Content-Length", "128")
		io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	c := HTTPCheck{AllowPrivate: true, URL: srv.URL, Timeout: testTimeout, JSONMetadata: true}
	out := HTTP(t.Context(), c)
	checkClass(t, out, model.ResultOK)
	if len(out.Metadata) != 0 {
		t.Errorf("short metadata read Metadata = %#v, want empty", out.Metadata)
	}
	if out.Warning != WarningJSONMetadataInvalid {
		t.Errorf("short metadata read warning = %q, want %q", out.Warning, WarningJSONMetadataInvalid)
	}

	c.ExpectBody = "ok"
	out = HTTP(t.Context(), c)
	checkClassAllowingMetadata(t, out, model.ResultUnreachable)
	if out.Err == "" {
		t.Error("short body assertion read Err is empty, want a diagnostic")
	}
	if len(out.Metadata) != 0 {
		t.Errorf("short body assertion read Metadata = %#v, want empty", out.Metadata)
	}
	if out.Warning != "" {
		t.Errorf("short body assertion read Warning = %q, want empty", out.Warning)
	}

	regexOut := HTTP(t.Context(), HTTPCheck{
		AllowPrivate:    true,
		URL:             srv.URL,
		Timeout:         testTimeout,
		ExpectBodyRegex: regexp.MustCompile("ok"),
		JSONMetadata:    true,
	})
	checkClassAllowingMetadata(t, regexOut, model.ResultUnreachable)
	if regexOut.Err == "" {
		t.Error("short regex body assertion read Err is empty, want a diagnostic")
	}
	if len(regexOut.Metadata) != 0 {
		t.Errorf("short regex body assertion read Metadata = %#v, want empty", regexOut.Metadata)
	}
	if regexOut.Warning != "" {
		t.Errorf("short regex body assertion read Warning = %q, want empty", regexOut.Warning)
	}

	failOut := HTTP(t.Context(), HTTPCheck{
		AllowPrivate: true,
		URL:          srv.URL + "/fail",
		Timeout:      testTimeout,
		ExpectStatus: []Range{{200, 200}},
		JSONMetadata: true,
	})
	checkClassAllowingMetadata(t, failOut, model.ResultAssertionFailed)
	if !strings.Contains(failOut.Err, "unexpected status 500") {
		t.Errorf("failing status short read Err = %q, want status diagnostic", failOut.Err)
	}
	if len(failOut.Metadata) != 0 {
		t.Errorf("failing status short read Metadata = %#v, want empty", failOut.Metadata)
	}
	if failOut.Warning != WarningJSONMetadataInvalid {
		t.Errorf("failing status short read Warning = %q, want %q", failOut.Warning, WarningJSONMetadataInvalid)
	}

	failAssertOut := HTTP(t.Context(), HTTPCheck{
		AllowPrivate: true,
		URL:          srv.URL + "/fail",
		Timeout:      testTimeout,
		ExpectStatus: []Range{{200, 200}},
		ExpectBody:   "ok",
		JSONMetadata: true,
	})
	checkClassAllowingMetadata(t, failAssertOut, model.ResultAssertionFailed)
	if !strings.Contains(failAssertOut.Err, "unexpected status 500") {
		t.Errorf("failing status with body assertion short read Err = %q, want status diagnostic", failAssertOut.Err)
	}
	if len(failAssertOut.Metadata) != 0 {
		t.Errorf("failing status with body assertion short read Metadata = %#v, want empty", failAssertOut.Metadata)
	}
	if failAssertOut.Warning != WarningJSONMetadataInvalid {
		t.Errorf("failing status with body assertion short read Warning = %q, want %q", failAssertOut.Warning, WarningJSONMetadataInvalid)
	}
}

func newPartialJSONServer(t *testing.T, status int) (string, <-chan struct{}) {
	t.Helper()
	flushed := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, ok := w.(http.Flusher)
		if !ok {
			t.Error("ResponseWriter is not a Flusher")
			return
		}
		w.Header().Set("Content-Length", "128")
		w.WriteHeader(status)
		io.WriteString(w, `{"ok":`)
		f.Flush()
		close(flushed)
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv.URL, flushed
}

func withFirstResponseByteTrace(ctx context.Context) (context.Context, <-chan struct{}) {
	got := make(chan struct{})
	var once sync.Once
	trace := &httptrace.ClientTrace{
		GotFirstResponseByte: func() {
			once.Do(func() { close(got) })
		},
	}
	return httptrace.WithClientTrace(ctx, trace), got
}

func requireFirstResponseByte(t *testing.T, got <-chan struct{}) {
	t.Helper()
	select {
	case <-got:
	default:
		t.Fatal("expected GotFirstResponseByte before check returned")
	}
}

func waitBeforeCancel(t *testing.T, flushed, gotFirstByte <-chan struct{}, done <-chan Outcome, cancel func()) Outcome {
	t.Helper()
	wait := func(ch <-chan struct{}, label string) {
		timer := time.NewTimer(testTimeout)
		defer timer.Stop()
		select {
		case out := <-done:
			t.Fatalf("check returned before %s: %+v", label, out)
		case <-ch:
		case <-timer.C:
			t.Fatalf("timed out waiting for %s", label)
		}
	}
	wait(flushed, "server flush")
	wait(gotFirstByte, "GotFirstResponseByte")
	yield := time.NewTimer(10 * time.Millisecond)
	defer yield.Stop()
	select {
	case out := <-done:
		t.Fatalf("check returned before cancel: %+v", out)
	case <-yield.C:
		cancel()
	}
	return <-done
}

func TestHTTP_JSONMetadataBodyReadTimeoutAndCancel(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		url, flushed := newPartialJSONServer(t, http.StatusOK)
		ctx, gotFirstByte := withFirstResponseByteTrace(t.Context())
		out := HTTP(ctx, HTTPCheck{
			AllowPrivate: true,
			URL:          url,
			Timeout:      250 * time.Millisecond,
			JSONMetadata: true,
		})
		select {
		case <-flushed:
		default:
			t.Fatal("expected response headers and prefix to be flushed before timeout")
		}
		requireFirstResponseByte(t, gotFirstByte)
		checkClass(t, out, model.ResultTimeout)
		if out.Err != "request timed out" {
			t.Errorf("Err = %q, want %q", out.Err, "request timed out")
		}
		if out.Warning != "" {
			t.Errorf("Warning = %q, want empty", out.Warning)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		url, flushed := newPartialJSONServer(t, http.StatusOK)
		baseCtx, gotFirstByte := withFirstResponseByteTrace(t.Context())
		ctx, cancel := context.WithCancel(baseCtx)
		defer cancel()
		done := make(chan Outcome, 1)
		go func() {
			done <- HTTP(ctx, HTTPCheck{
				AllowPrivate: true,
				URL:          url,
				Timeout:      testTimeout,
				JSONMetadata: true,
			})
		}()
		out := waitBeforeCancel(t, flushed, gotFirstByte, done, cancel)
		checkClass(t, out, model.ResultTimeout)
		if out.Err != "request canceled" {
			t.Errorf("Err = %q, want %q", out.Err, "request canceled")
		}
		if out.Warning != "" {
			t.Errorf("Warning = %q, want empty", out.Warning)
		}
	})

	t.Run("canceled context with custom cause", func(t *testing.T) {
		url, flushed := newPartialJSONServer(t, http.StatusOK)
		baseCtx, gotFirstByte := withFirstResponseByteTrace(t.Context())
		ctx, cancel := context.WithCancelCause(baseCtx)
		cause := errors.New("custom cancel")
		defer cancel(nil)
		done := make(chan Outcome, 1)
		go func() {
			done <- HTTP(ctx, HTTPCheck{
				AllowPrivate: true,
				URL:          url,
				Timeout:      testTimeout,
				JSONMetadata: true,
			})
		}()
		out := waitBeforeCancel(t, flushed, gotFirstByte, done, func() { cancel(cause) })
		checkClass(t, out, model.ResultTimeout)
		if out.Err != "request canceled" {
			t.Errorf("Err = %q, want %q", out.Err, "request canceled")
		}
		if out.Warning != "" {
			t.Errorf("Warning = %q, want empty", out.Warning)
		}
	})

	t.Run("deadline exceeded with custom cause", func(t *testing.T) {
		url, flushed := newPartialJSONServer(t, http.StatusOK)
		baseCtx, gotFirstByte := withFirstResponseByteTrace(t.Context())
		cause := errors.New("custom deadline")
		ctx, cancel := context.WithDeadlineCause(baseCtx, time.Now().Add(250*time.Millisecond), cause)
		defer cancel()
		out := HTTP(ctx, HTTPCheck{
			AllowPrivate: true,
			URL:          url,
			Timeout:      testTimeout,
			JSONMetadata: true,
		})
		select {
		case <-flushed:
		default:
			t.Fatal("expected response headers and prefix to be flushed before deadline")
		}
		requireFirstResponseByte(t, gotFirstByte)
		checkClass(t, out, model.ResultTimeout)
		if out.Err != "request timed out" {
			t.Errorf("Err = %q, want %q", out.Err, "request timed out")
		}
		if out.Warning != "" {
			t.Errorf("Warning = %q, want empty", out.Warning)
		}
	})

	t.Run("failing status body read timeout", func(t *testing.T) {
		url, flushed := newPartialJSONServer(t, http.StatusInternalServerError)
		ctx, gotFirstByte := withFirstResponseByteTrace(t.Context())
		out := HTTP(ctx, HTTPCheck{
			AllowPrivate: true,
			URL:          url,
			Timeout:      250 * time.Millisecond,
			ExpectStatus: []Range{{200, 200}},
			JSONMetadata: true,
		})
		select {
		case <-flushed:
		default:
			t.Fatal("expected response headers and prefix to be flushed before timeout")
		}
		requireFirstResponseByte(t, gotFirstByte)
		checkClassAllowingMetadata(t, out, model.ResultAssertionFailed)
		if !strings.Contains(out.Err, "unexpected status 500") {
			t.Errorf("Err = %q, want status diagnostic", out.Err)
		}
		if len(out.Metadata) != 0 {
			t.Errorf("Metadata = %#v, want empty", out.Metadata)
		}
		if out.Warning != "" {
			t.Errorf("Warning = %q, want empty", out.Warning)
		}
	})

	t.Run("failing status body read canceled", func(t *testing.T) {
		url, flushed := newPartialJSONServer(t, http.StatusInternalServerError)
		baseCtx, gotFirstByte := withFirstResponseByteTrace(t.Context())
		ctx, cancel := context.WithCancelCause(baseCtx)
		cause := errors.New("custom cancel")
		defer cancel(nil)
		done := make(chan Outcome, 1)
		go func() {
			done <- HTTP(ctx, HTTPCheck{
				AllowPrivate: true,
				URL:          url,
				Timeout:      testTimeout,
				ExpectStatus: []Range{{200, 200}},
				JSONMetadata: true,
			})
		}()
		out := waitBeforeCancel(t, flushed, gotFirstByte, done, func() { cancel(cause) })
		checkClassAllowingMetadata(t, out, model.ResultAssertionFailed)
		if !strings.Contains(out.Err, "unexpected status 500") {
			t.Errorf("Err = %q, want status diagnostic", out.Err)
		}
		if len(out.Metadata) != 0 {
			t.Errorf("Metadata = %#v, want empty", out.Metadata)
		}
		if out.Warning != "" {
			t.Errorf("Warning = %q, want empty", out.Warning)
		}
	})

	t.Run("ok status with body assertion timeout", func(t *testing.T) {
		url, flushed := newPartialJSONServer(t, http.StatusOK)
		ctx, gotFirstByte := withFirstResponseByteTrace(t.Context())
		out := HTTP(ctx, HTTPCheck{
			AllowPrivate: true,
			URL:          url,
			Timeout:      250 * time.Millisecond,
			ExpectBody:   "ok",
			JSONMetadata: true,
		})
		select {
		case <-flushed:
		default:
			t.Fatal("expected response headers and prefix to be flushed before timeout")
		}
		requireFirstResponseByte(t, gotFirstByte)
		checkClass(t, out, model.ResultTimeout)
		if out.Err != "request timed out" {
			t.Errorf("Err = %q, want %q", out.Err, "request timed out")
		}
		if out.Warning != "" {
			t.Errorf("Warning = %q, want empty", out.Warning)
		}
	})

	t.Run("ok status with body assertion canceled", func(t *testing.T) {
		url, flushed := newPartialJSONServer(t, http.StatusOK)
		baseCtx, gotFirstByte := withFirstResponseByteTrace(t.Context())
		ctx, cancel := context.WithCancelCause(baseCtx)
		cause := errors.New("custom cancel")
		defer cancel(nil)
		done := make(chan Outcome, 1)
		go func() {
			done <- HTTP(ctx, HTTPCheck{
				AllowPrivate: true,
				URL:          url,
				Timeout:      testTimeout,
				ExpectBody:   "ok",
				JSONMetadata: true,
			})
		}()
		out := waitBeforeCancel(t, flushed, gotFirstByte, done, func() { cancel(cause) })
		checkClass(t, out, model.ResultTimeout)
		if out.Err != "request canceled" {
			t.Errorf("Err = %q, want %q", out.Err, "request canceled")
		}
		if out.Warning != "" {
			t.Errorf("Warning = %q, want empty", out.Warning)
		}
	})

	t.Run("failing status with body assertion timeout", func(t *testing.T) {
		url, flushed := newPartialJSONServer(t, http.StatusInternalServerError)
		ctx, gotFirstByte := withFirstResponseByteTrace(t.Context())
		out := HTTP(ctx, HTTPCheck{
			AllowPrivate: true,
			URL:          url,
			Timeout:      250 * time.Millisecond,
			ExpectStatus: []Range{{200, 200}},
			ExpectBody:   "ok",
			JSONMetadata: true,
		})
		select {
		case <-flushed:
		default:
			t.Fatal("expected response headers and prefix to be flushed before timeout")
		}
		requireFirstResponseByte(t, gotFirstByte)
		checkClassAllowingMetadata(t, out, model.ResultAssertionFailed)
		if !strings.Contains(out.Err, "unexpected status 500") {
			t.Errorf("Err = %q, want status diagnostic", out.Err)
		}
		if len(out.Metadata) != 0 {
			t.Errorf("Metadata = %#v, want empty", out.Metadata)
		}
		if out.Warning != "" {
			t.Errorf("Warning = %q, want empty", out.Warning)
		}
	})

	t.Run("failing status with body assertion canceled", func(t *testing.T) {
		url, flushed := newPartialJSONServer(t, http.StatusInternalServerError)
		baseCtx, gotFirstByte := withFirstResponseByteTrace(t.Context())
		ctx, cancel := context.WithCancelCause(baseCtx)
		cause := errors.New("custom cancel")
		defer cancel(nil)
		done := make(chan Outcome, 1)
		go func() {
			done <- HTTP(ctx, HTTPCheck{
				AllowPrivate: true,
				URL:          url,
				Timeout:      testTimeout,
				ExpectStatus: []Range{{200, 200}},
				ExpectBody:   "ok",
				JSONMetadata: true,
			})
		}()
		out := waitBeforeCancel(t, flushed, gotFirstByte, done, func() { cancel(cause) })
		checkClassAllowingMetadata(t, out, model.ResultAssertionFailed)
		if !strings.Contains(out.Err, "unexpected status 500") {
			t.Errorf("Err = %q, want status diagnostic", out.Err)
		}
		if len(out.Metadata) != 0 {
			t.Errorf("Metadata = %#v, want empty", out.Metadata)
		}
		if out.Warning != "" {
			t.Errorf("Warning = %q, want empty", out.Warning)
		}
	})
}

// TestHTTP_JSONMetadataTruncatedPrefixIsRefused is the regression for accepting
// a complete-looking prefix: the first BodyLimit bytes are exactly one valid
// object, but the response continues past the cap. The tail is never seen, so
// extraction must refuse the prefix rather than record values selected by the
// limit.
func TestHTTP_JSONMetadataTruncatedPrefixIsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"a":1}trailing bytes beyond the cap`)
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate: true,
		URL:          srv.URL,
		Timeout:      testTimeout,
		BodyLimit:    int64(len(`{"a":1}`)),
		JSONMetadata: true,
	})
	if !o.OK || o.Class != model.ResultOK {
		t.Fatalf("OK = %v class = %q, want the status assertion to decide health", o.OK, o.Class)
	}
	if o.Warning != WarningJSONMetadataInvalid {
		t.Errorf("Warning = %q, want %q: the retained prefix is not the whole body", o.Warning, WarningJSONMetadataInvalid)
	}
	if len(o.Metadata) != 0 {
		t.Errorf("Metadata = %#v, want empty for a truncated read", o.Metadata)
	}

	// The same body that ends at the limit is complete, so it is not truncated.
	srvExact := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"a":1}`)
	}))
	defer srvExact.Close()

	o = HTTP(context.Background(), HTTPCheck{
		AllowPrivate: true,
		URL:          srvExact.URL,
		Timeout:      testTimeout,
		BodyLimit:    int64(len(`{"a":1}`)),
		JSONMetadata: true,
	})
	if o.Warning != "" {
		t.Errorf("Warning = %q, want none for a body that ends exactly at the limit", o.Warning)
	}
	if got := o.Metadata["a"]; got != json.Number("1") {
		t.Errorf("metadata[a] = %#v, want json.Number(\"1\")", got)
	}
}

// TestHTTP_JSONMetadataOnAssertionFailure covers §5.5's independence from the
// verdict: a failing status assertion classifies the check, and the body's
// metadata is still recorded when it parses.
func TestHTTP_JSONMetadataOnAssertionFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"error":"boom","code":500}`)
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate: true,
		URL:          srv.URL,
		Timeout:      testTimeout,
		ExpectStatus: []Range{{Lo: 200, Hi: 200}},
		JSONMetadata: true,
	})
	checkClassAllowingMetadata(t, o, model.ResultAssertionFailed)
	if got := o.Metadata["error"]; got != "boom" {
		t.Errorf("metadata[error] = %#v, want the body's value on a failing response", got)
	}
	if got := o.Metadata["code"]; got != json.Number("500") {
		t.Errorf("metadata[code] = %#v, want json.Number(\"500\")", got)
	}
	if o.Warning != "" {
		t.Errorf("Warning = %q, want none: the body parses", o.Warning)
	}
}

// TestHTTP_JSONMetadataOnBodyAssertionFailure covers the other early-return
// path: a body substring miss is an assertion failure, and the parsed body
// still yields its metadata.
func TestHTTP_JSONMetadataOnBodyAssertionFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"state":"degraded"}`)
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate: true,
		URL:          srv.URL,
		Timeout:      testTimeout,
		ExpectBody:   "healthy",
		JSONMetadata: true,
	})
	checkClassAllowingMetadata(t, o, model.ResultAssertionFailed)
	if got := o.Metadata["state"]; got != "degraded" {
		t.Errorf("metadata[state] = %#v, want the body's value on a body-assertion failure", got)
	}
}

// TestHTTP_JSONMetadataWithinBodyLimit proves extraction reads the same bounded
// body the assertions do: an object larger than the limit is a warning, not an
// unbounded read.
func TestHTTP_JSONMetadataWithinBodyLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"pad":"`+strings.Repeat("x", 200)+`","tail":"beyond"}`)
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate: true,
		URL:          srv.URL,
		Timeout:      testTimeout,
		BodyLimit:    64,
		JSONMetadata: true,
	})
	if !o.OK || o.Class != model.ResultOK {
		t.Fatalf("OK = %v class = %q, want the status assertion to decide health", o.OK, o.Class)
	}
	if o.Warning != WarningJSONMetadataInvalid {
		t.Errorf("Warning = %q, want %q: a truncated body is not a complete object", o.Warning, WarningJSONMetadataInvalid)
	}
	if len(o.Metadata) != 0 {
		t.Errorf("Metadata = %#v, want empty", o.Metadata)
	}
}
