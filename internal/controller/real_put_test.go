package controller

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/execstream"
)

type delayedInput struct{ *recordInput }

func (d delayedInput) Read() (byte, []byte, error) {
	channel, b, err := d.recordInput.Read()
	if channel == 3 {
		// The client has finished sending the body. Wait for the HTTP server
		// to resume its background read before the worker acknowledges success.
		time.Sleep(30 * time.Millisecond)
	}
	return channel, b, err
}

func TestTemporaryUploadHTTP1(t *testing.T) {
	f, j, a := newJobs(t)
	var compressed bytes.Buffer
	writer, err := gzip.NewWriterLevel(&compressed, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = writer.Write(bytes.Repeat([]byte{7}, 4096)); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	record := &recordInput{testPipe: newPipe()}
	f.c.opener = func(_ context.Context, cmd execstream.PodCommand) (execstream.Socket, error) {
		if cmd.Container != "renderer" || !slices.Equal(cmd.Args, []string{"/render", "read", objectID, "4096"}) {
			return nil, errors.New("bad receiver")
		}
		return delayedInput{record}, nil
	}
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		if r.ProtoMajor != 1 || r.ProtoMinor != 1 || !slices.Equal(r.TransferEncoding, []string{"chunked"}) || r.ContentLength != -1 {
			t.Error("expected HTTP/1.1 chunked input")
		}
		a.ServeHTTP(w, r)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "PUT", server.URL+"/v1/tasks/"+objectID, io.NopCloser(bytes.NewReader(compressed.Bytes())))
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer example")
	req.Header.Set("X-Input-Size", "4096")
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var reply map[string]string
	err = json.NewDecoder(res.Body).Decode(&reply)
	<-done
	if err != nil || res.StatusCode != 201 || j.creates != 1 || j.removes != 0 || j.job == nil || reply["job"] != j.job.Metadata.Name || !bytes.Equal(record.Bytes(), compressed.Bytes()) {
		t.Fatalf("status %d create %d delete %d bytes %d/%d response error %v", res.StatusCode, j.creates, j.removes, len(record.Bytes()), compressed.Len(), err)
	}
}
