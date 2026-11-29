package foss

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// A minimal XML-RPC client: the scalar parameter types OpenNebula takes
// (string, int, boolean) and the response shape it returns (one array of
// scalars, or a fault).

// xmlrpcEncode builds a methodCall document.
func xmlrpcEncode(method string, params ...interface{}) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0"?><methodCall><methodName>`)
	_ = xml.EscapeText(&b, []byte(method))
	b.WriteString(`</methodName><params>`)
	for _, p := range params {
		b.WriteString(`<param><value>`)
		switch v := p.(type) {
		case string:
			b.WriteString(`<string>`)
			_ = xml.EscapeText(&b, []byte(v))
			b.WriteString(`</string>`)
		case int:
			fmt.Fprintf(&b, `<int>%d</int>`, v)
		case bool:
			if v {
				b.WriteString(`<boolean>1</boolean>`)
			} else {
				b.WriteString(`<boolean>0</boolean>`)
			}
		default:
			return nil, fmt.Errorf("xmlrpc: unsupported parameter type %T", p)
		}
		b.WriteString(`</value></param>`)
	}
	b.WriteString(`</params></methodCall>`)
	return b.Bytes(), nil
}

type xmlrpcValue struct {
	String  *string `xml:"string"`
	Int     *string `xml:"int"`
	I4      *string `xml:"i4"`
	I8      *string `xml:"i8"`
	Boolean *string `xml:"boolean"`
	Array   *struct {
		Values []xmlrpcValue `xml:"data>value"`
	} `xml:"array"`
	Struct *struct {
		Members []struct {
			Name  string      `xml:"name"`
			Value xmlrpcValue `xml:"value"`
		} `xml:"member"`
	} `xml:"struct"`
	// A value with no type element is a string.
	Text string `xml:",chardata"`
}

// scalar converts a value to string, int or bool.
func (v xmlrpcValue) scalar() interface{} {
	switch {
	case v.Boolean != nil:
		return strings.TrimSpace(*v.Boolean) == "1"
	case v.Int != nil, v.I4 != nil, v.I8 != nil:
		raw := v.Int
		if raw == nil {
			raw = v.I4
		}
		if raw == nil {
			raw = v.I8
		}
		n, _ := strconv.Atoi(strings.TrimSpace(*raw))
		return n
	case v.String != nil:
		return *v.String
	default:
		return v.Text
	}
}

type xmlrpcResponse struct {
	Params []xmlrpcValue `xml:"params>param>value"`
	Fault  *xmlrpcValue  `xml:"fault>value"`
}

// xmlrpcDecode returns the elements of the array a method returned.
func xmlrpcDecode(data []byte) ([]interface{}, error) {
	var resp xmlrpcResponse
	if err := xml.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("the response is not XML-RPC: %w", err)
	}
	if resp.Fault != nil {
		msg := "the server reported a fault"
		if resp.Fault.Struct != nil {
			for _, m := range resp.Fault.Struct.Members {
				if m.Name == "faultString" {
					msg = fmt.Sprint(m.Value.scalar())
				}
			}
		}
		return nil, errors.New(msg)
	}
	if len(resp.Params) != 1 || resp.Params[0].Array == nil {
		return nil, errors.New("the response is not the expected XML-RPC array")
	}
	out := make([]interface{}, 0, len(resp.Params[0].Array.Values))
	for _, v := range resp.Params[0].Array.Values {
		out = append(out, v.scalar())
	}
	return out, nil
}

// xmlrpcCall posts one method call and returns the response array.
func xmlrpcCall(ctx context.Context, client *http.Client, endpoint, method string, params ...interface{}) ([]interface{}, error) {
	payload, err := xmlrpcEncode(method, params...)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "text/xml")
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// url.Error repeats the URL; the caller names the endpoint itself.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &xmlrpcHTTPError{Status: resp.StatusCode, RetryAfter: resp.Header.Get("Retry-After")}
	}
	return xmlrpcDecode(body)
}

// xmlrpcHTTPError is an HTTP-level failure: the XML-RPC server, or a proxy
// in front of it, answered with something other than 200.
type xmlrpcHTTPError struct {
	Status     int
	RetryAfter string
}

func (e *xmlrpcHTTPError) Error() string {
	return fmt.Sprintf("HTTP %d %s", e.Status, http.StatusText(e.Status))
}
