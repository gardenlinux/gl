package execenv

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestToPayload_Success(t *testing.T) {
	t.Parallel()
	p := &execParams{
		Commands: [][]string{{"echo", "hi"}},
		Dir:      "/tmp",
	}
	payload, err := toPayload(p)
	require.NoError(t, err)
	require.Equal(t, "/tmp", payload["dir"])
}

func TestFromPayload_InvalidType(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"commands": make(chan int),
	}
	_, err := fromPayload[execParams](payload)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot decode payload")
}

func TestFromPayload_Success(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"commands": []any{[]any{"echo", "hi"}},
		"dir":      "/tmp",
		"quiet":    true,
	}
	p, err := fromPayload[execParams](payload)
	require.NoError(t, err)
	require.Equal(t, [][]string{{"echo", "hi"}}, p.Commands)
	require.Equal(t, "/tmp", p.Dir)
	require.True(t, p.Quiet)
}

func TestUnmarshalRequest_Invalid(t *testing.T) {
	t.Parallel()
	_, dec, err := newCBORCodecs()
	require.NoError(t, err)
	_, err = unmarshalRequest(dec, []byte("not cbor"))
	require.Error(t, err)
}

func TestUnmarshalResponse_Invalid(t *testing.T) {
	t.Parallel()
	_, dec, err := newCBORCodecs()
	require.NoError(t, err)
	_, err = unmarshalResponse(dec, []byte("not cbor"))
	require.Error(t, err)
}

// A Go string can hold any bytes, and so can arguments, variables and file names on Linux.
func TestMarshalUnmarshal_InvalidUTF8(t *testing.T) {
	t.Parallel()
	enc, dec, err := newCBORCodecs()
	require.NoError(t, err)

	const raw = "a\xffb"
	req := &request{
		ID:   "id",
		Type: "exec",
		Payload: map[string]any{
			"dir": raw,
		},
	}
	data, err := marshalRequest(enc, req)
	require.NoError(t, err)
	gotReq, err := unmarshalRequest(dec, data)
	require.NoError(t, err)
	require.Equal(t, req, gotReq)

	resp := &response{
		ID:      "id",
		Error:   raw,
		Payload: map[string]any{},
	}
	data, err = marshalResponse(enc, resp)
	require.NoError(t, err)
	gotResp, err := unmarshalResponse(dec, data)
	require.NoError(t, err)
	require.Equal(t, resp, gotResp)
}

func TestMarshalUnmarshalResponse_ExecErrs(t *testing.T) {
	t.Parallel()
	enc, dec, err := newCBORCodecs()
	require.NoError(t, err)
	execRes := &execResult{
		Errs: []execResultErr{
			{Err: "cannot start \"x\": not found\nsecond line"},
			{},
			{Err: "\"sh\" failed: exit status 3", Command: []string{"sh", "-c", "exit 3"}, ExitStatus: 3},
			{Command: []string{"", "ä\n\x00"}, ExitStatus: -1},
			{Command: []string{"yes"}, ExitStatus: 255},
		},
	}
	payload, err := toPayload(execRes)
	require.NoError(t, err)
	errs, ok := payload["errs"].([]map[string]any)
	require.True(t, ok)
	require.Equal(t, map[string]any{"err": "\"sh\" failed: exit status 3", "command": []string{"sh", "-c", "exit 3"}, "exit_status": 3},
		errs[2], "the names come from the tags")
	data, err := marshalResponse(enc, &response{
		ID:      "id",
		Payload: payload,
	})
	require.NoError(t, err)

	resp, err := unmarshalResponse(dec, data)
	require.NoError(t, err)
	require.Empty(t, resp.Error, "a failed command is not a failed request")
	got, err := fromPayload[execResult](resp.Payload)
	require.NoError(t, err)
	require.Equal(t, execRes, got)
}

func TestMarshalUnmarshalRequest_Roundtrip(t *testing.T) {
	t.Parallel()
	enc, dec, err := newCBORCodecs()
	require.NoError(t, err)

	req := &request{
		ID:   "test-id",
		Type: "exec",
		Payload: map[string]any{
			"commands": []any{[]any{"echo", "hi"}},
			"dir":      "/tmp",
		},
	}
	data, err := marshalRequest(enc, req)
	require.NoError(t, err)

	var got *request
	got, err = unmarshalRequest(dec, data)
	require.NoError(t, err)
	require.Equal(t, req.ID, got.ID)
	require.Equal(t, req.Type, got.Type)
	require.False(t, got.Canceled)
	require.Equal(t, "/tmp", got.Payload["dir"])

	req.Canceled = true
	data, err = marshalRequest(enc, req)
	require.NoError(t, err)
	got, err = unmarshalRequest(dec, data)
	require.NoError(t, err)
	require.Equal(t, req, got)
}

func TestMarshalUnmarshalResponse_Roundtrip(t *testing.T) {
	t.Parallel()
	enc, dec, err := newCBORCodecs()
	require.NoError(t, err)

	resp := &response{
		ID: "test-id",
		Payload: map[string]any{
			"path": "/tmp/x",
		},
	}
	data, err := marshalResponse(enc, resp)
	require.NoError(t, err)

	var got *response
	got, err = unmarshalResponse(dec, data)
	require.NoError(t, err)
	require.Equal(t, resp.ID, got.ID)
	require.Empty(t, got.Error)
	require.Equal(t, resp.Payload, got.Payload)
}

func TestMarshalUnmarshalResponse_WithError(t *testing.T) {
	t.Parallel()
	enc, dec, err := newCBORCodecs()
	require.NoError(t, err)

	resp := &response{
		ID:    "c",
		Error: "something failed",
	}
	data, err := marshalResponse(enc, resp)
	require.NoError(t, err)

	var got *response
	got, err = unmarshalResponse(dec, data)
	require.NoError(t, err)
	require.Equal(t, "something failed", got.Error)
}
