package mcptasks

import (
	"encoding/json"
	"errors"
	"fmt"
)

// UpdateParams is the params object of a 2026-07-28 tasks/update request:
// the task and the responses to some of its outstanding inputRequests, keyed
// by the request keys the server issued.
type UpdateParams struct {
	TaskID         string
	InputResponses map[string]json.RawMessage
}

// EncodeUpdateParams encodes the params of a tasks/update request.
func EncodeUpdateParams(u UpdateParams) ([]byte, error) {
	if err := u.validate(); err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		TaskID         string                     `json:"taskId"`
		InputResponses map[string]json.RawMessage `json:"inputResponses"`
	}{u.TaskID, u.InputResponses})
}

// DecodeUpdateParams decodes the params of a tasks/update request by exact
// member names: a non-empty taskId and an inputResponses object (without
// repeated keys) whose entries are objects. Which keys are outstanding is the
// receiver's decision, not the codec's.
func DecodeUpdateParams(raw []byte) (UpdateParams, error) {
	f, err := decodeObject(raw)
	if err != nil {
		return UpdateParams{}, err
	}
	var u UpdateParams
	if u.TaskID, err = f.requiredStr("taskId"); err != nil {
		return UpdateParams{}, err
	}
	ir, ok := f["inputResponses"]
	if !ok {
		return UpdateParams{}, errors.New("mcptasks: missing inputResponses")
	}
	irf, err := decodeObject(ir)
	if err != nil {
		return UpdateParams{}, errors.New("mcptasks: inputResponses is not an object")
	}
	u.InputResponses = make(map[string]json.RawMessage, len(irf))
	for k, v := range irf {
		u.InputResponses[k] = v
	}
	if err := u.validate(); err != nil {
		return UpdateParams{}, err
	}
	return u, nil
}

func (u UpdateParams) validate() error {
	if u.TaskID == "" {
		return errors.New("mcptasks: update has no taskId")
	}
	if u.InputResponses == nil {
		return errors.New("mcptasks: update has no inputResponses")
	}
	for k, v := range u.InputResponses {
		if !isJSONObject(v) {
			return fmt.Errorf("mcptasks: input response %q is not an object", k)
		}
	}
	return nil
}

// EncodeAck is the empty 2026-07-28 acknowledgement that answers tasks/update
// and tasks/cancel.
func EncodeAck() []byte { return []byte(`{"resultType":"complete"}`) }

// DecodeAck checks a 2026-07-28 tasks/update or tasks/cancel result: the empty
// acknowledgement, an object with resultType "complete" and nothing else but
// an optional _meta object (a tasks/get-shaped result is not an ack).
func DecodeAck(raw []byte) error {
	f, err := decodeObject(raw)
	if err != nil {
		return err
	}
	if err := expectResultType(f, ResultTypeComplete); err != nil {
		return err
	}
	for k, v := range f {
		switch k {
		case "resultType":
		case "_meta":
			if !isJSONObject(v) {
				return errors.New("mcptasks: ack _meta is not an object")
			}
		default:
			return fmt.Errorf("mcptasks: an acknowledgement carries no %s", k)
		}
	}
	return nil
}
