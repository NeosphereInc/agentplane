package export

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

type partialAck struct{ rejected int64 }

func (p *partialAck) Error() string {
	return fmt.Sprintf("OTLP partial acknowledgement (%d spans rejected)", p.rejected)
}

type otlp struct {
	client   *http.Client
	endpoint string
}

func openOTLP(ctx context.Context, endpoint string) (*otlp, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("OTLP requires an HTTP(S) receiver URL without credentials, query or fragment")
	}
	o := &otlp{endpoint: endpoint, client: &http.Client{
		Timeout:       2 * time.Second,
		Transport:     &http.Transport{MaxIdleConnsPerHost: 1, IdleConnTimeout: 30 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	if err := o.send(ctx, nil); err != nil {
		o.client.CloseIdleConnections()
		return nil, err
	}
	return o, nil
}

type attribute struct {
	Key   string         `json:"key"`
	Value attributeValue `json:"value"`
}

// OTLP encodes integers as decimal strings. A present empty string is a value.
type attributeValue struct {
	Int    string  `json:"intValue,omitempty"`
	String *string `json:"stringValue,omitempty"`
}

type spanStatus struct {
	Code int `json:"code"`
}

type span struct {
	TraceID      string      `json:"traceId"`
	SpanID       string      `json:"spanId"`
	ParentSpanID string      `json:"parentSpanId,omitempty"`
	Name         string      `json:"name"`
	Start        string      `json:"startTimeUnixNano"`
	End          string      `json:"endTimeUnixNano"`
	Attributes   []attribute `json:"attributes,omitempty"`
	Status       spanStatus  `json:"status,omitzero"`
}

type scopeSpans struct {
	Scope struct {
		Name string `json:"name"`
	} `json:"scope"`
	Spans []span `json:"spans"`
}

type resourceSpans struct {
	ScopeSpans []scopeSpans `json:"scopeSpans"`
}

type traceRequest struct {
	ResourceSpans []resourceSpans `json:"resourceSpans"`
}

func marshalSpans(batch []item) ([]byte, error) {
	if len(batch) == 0 {
		return []byte(`{"resourceSpans":[]}`), nil
	}
	spans := make([]span, 0, len(batch))
	for _, i := range batch {
		e := i.event
		if !validID(e.TraceID, 32) || !validID(e.SpanID, 16) || (e.ParentSpanID != "" && !validID(e.ParentSpanID, 16)) {
			return nil, errors.New("invalid trace or span identifier")
		}
		s := span{TraceID: e.TraceID, SpanID: e.SpanID, ParentSpanID: e.ParentSpanID, Name: e.Name,
			Start: strconv.FormatInt(e.Start.UnixNano(), 10), End: strconv.FormatInt(e.Start.Add(e.End.Sub(e.Start)).UnixNano(), 10)}
		for _, v := range []struct {
			k string
			n *int64
		}{{"tokens_in", e.TokensIn}, {"tokens_out", e.TokensOut}} {
			if v.n != nil {
				s.Attributes = append(s.Attributes, attribute{v.k, attributeValue{Int: strconv.FormatInt(*v.n, 10)}})
			}
		}
		for k, v := range e.Attributes {
			s.Attributes = append(s.Attributes, attribute{k, attributeValue{String: &v}})
		}
		if e.Failed {
			s.Status.Code = 2
		}
		spans = append(spans, s)
	}
	scope := scopeSpans{Spans: spans}
	scope.Scope.Name = "agent-engine"
	resource := resourceSpans{ScopeSpans: []scopeSpans{scope}}
	return json.Marshal(traceRequest{ResourceSpans: []resourceSpans{resource}})
}

func (o *otlp) send(ctx context.Context, batch []item) error {
	payload, err := marshalSpans(batch)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.endpoint, bytes.NewReader(payload))
	if err != nil {
		return errors.New("invalid OTLP request")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := o.client.Do(req)
	if err != nil {
		return errors.New("OTLP receiver unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("OTLP receiver returned HTTP %d", resp.StatusCode)
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return errors.New("OTLP receiver did not acknowledge with application/json")
	}
	const maxReply = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err != nil || len(data) > maxReply {
		return errors.New("invalid OTLP acknowledgement")
	}
	var ack struct {
		Error   json.RawMessage `json:"error"`
		Code    json.RawMessage `json:"code"`
		Success *bool           `json:"success"`
		Partial *struct {
			Rejected json.Number `json:"rejectedSpans"`
		} `json:"partialSuccess"`
	}
	if err := json.Unmarshal(data, &ack); err != nil || len(bytes.TrimSpace(data)) == 0 || bytes.TrimSpace(data)[0] != '{' {
		return errors.New("invalid OTLP JSON acknowledgement")
	}
	// An OTLP success response may contain future fields. Recognizable HTTP
	// error and google.rpc.Status envelopes are not export acknowledgements.
	if (ack.Error != nil && string(ack.Error) != "null") ||
		(ack.Code != nil && string(ack.Code) != "0" && string(ack.Code) != `"0"`) ||
		(ack.Success != nil && !*ack.Success) {
		return errors.New("OTLP receiver returned an error document")
	}
	if ack.Partial != nil {
		var n int64
		if ack.Partial.Rejected != "" {
			n, err = ack.Partial.Rejected.Int64()
		}
		if err != nil || n < 0 || n > int64(len(batch)) {
			return errors.New("invalid OTLP rejection count")
		}
		if n > 0 {
			return &partialAck{n}
		}
	}
	return nil
}

func (o *otlp) finish(context.Context, uint64) error { o.client.CloseIdleConnections(); return nil }
