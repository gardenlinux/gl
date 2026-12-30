package execenv

import (
	"fmt"
	"maps"

	"github.com/fxamacker/cbor/v2"
	"github.com/go-viper/mapstructure/v2"
)

func newCBORCodecs() (cbor.EncMode, cbor.DecMode, error) {
	enc, err := cbor.EncOptions{
		Sort: cbor.SortCoreDeterministic,
	}.EncMode()
	if err != nil {
		return nil, nil, fmt.Errorf("cannot create CBOR encoder: %w", err)
	}

	var dec cbor.DecMode
	dec, err = cbor.DecOptions{
		UTF8: cbor.UTF8DecodeInvalid,
	}.DecMode()
	if err != nil {
		return nil, nil, fmt.Errorf("cannot create CBOR decoder: %w", err)
	}

	return enc, dec, nil
}

type request struct {
	ID       string
	Type     string
	Canceled bool
	Payload  map[string]any
	fds      []int
}

func marshalRequest(enc cbor.EncMode, r *request) ([]byte, error) {
	raw := make(map[string]any, len(r.Payload)+2)
	maps.Copy(raw, r.Payload)
	raw["id"] = r.ID
	raw["type"] = r.Type
	if r.Canceled {
		raw["canceled"] = r.Canceled
	}

	return enc.Marshal(raw)
}

func unmarshalRequest(dec cbor.DecMode, data []byte) (*request, error) {
	var raw map[string]any
	err := dec.Unmarshal(data, &raw)
	if err != nil {
		return nil, err
	}

	r := &request{}
	v, ok := raw["id"]
	if ok {
		r.ID, _ = v.(string)
		delete(raw, "id")
	}
	v, ok = raw["type"]
	if ok {
		r.Type, _ = v.(string)
		delete(raw, "type")
	}
	v, ok = raw["canceled"]
	if ok {
		r.Canceled, _ = v.(bool)
		delete(raw, "canceled")
	}
	r.Payload = raw

	return r, nil
}

type response struct {
	ID      string
	Error   string
	Payload map[string]any
}

func marshalResponse(enc cbor.EncMode, r *response) ([]byte, error) {
	raw := make(map[string]any, len(r.Payload)+2)
	maps.Copy(raw, r.Payload)
	raw["id"] = r.ID
	if r.Error != "" {
		raw["error"] = r.Error
	}

	return enc.Marshal(raw)
}

func unmarshalResponse(dec cbor.DecMode, data []byte) (*response, error) {
	var raw map[string]any
	err := dec.Unmarshal(data, &raw)
	if err != nil {
		return nil, err
	}

	r := &response{}
	v, ok := raw["id"]
	if ok {
		r.ID, _ = v.(string)
		delete(raw, "id")
	}
	v, ok = raw["error"]
	if ok {
		r.Error, _ = v.(string)
		delete(raw, "error")
	}
	r.Payload = raw

	return r, nil
}

func toPayload[T any](v *T) (map[string]any, error) {
	var payload map[string]any
	err := mapstructure.Decode(v, &payload)
	if err != nil {
		return nil, fmt.Errorf("cannot encode payload: %w", err)
	}

	return payload, nil
}

func fromPayload[T any](payload map[string]any) (*T, error) {
	v := new(T)

	d, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		Result:           v,
		WeaklyTypedInput: true,
	})
	if err != nil {
		return nil, fmt.Errorf("cannot decode payload: %w", err)
	}

	err = d.Decode(payload)
	if err != nil {
		return nil, fmt.Errorf("cannot decode payload: %w", err)
	}

	return v, nil
}
