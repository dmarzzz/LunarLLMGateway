package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
)

// Limits of one public JSON-RPC request.
const (
	maxRPCBody  = 1 << 20
	maxRPCBatch = 100
)

// JSON-RPC error codes.
const (
	rpcParseError     = -32700
	rpcInvalidRequest = -32600
	rpcMethodNotFound = -32601
)

// rpcMethods are the only methods the public RPC origin forwards: what wallets
// and zkapi-clientd use. The node behind it is anvil, whose other namespaces
// (anvil_*, evm_*, hardhat_*, debug_*) rewrite the chain, and whose
// eth_sendTransaction signs for its unlocked accounts. Names match exactly.
var rpcMethods = map[string]bool{
	"eth_blockNumber":           true,
	"eth_call":                  true,
	"eth_chainId":               true,
	"eth_estimateGas":           true,
	"eth_feeHistory":            true,
	"eth_gasPrice":              true,
	"eth_getBalance":            true,
	"eth_getBlockByHash":        true,
	"eth_getBlockByNumber":      true,
	"eth_getCode":               true,
	"eth_getLogs":               true,
	"eth_getTransactionByHash":  true,
	"eth_getTransactionCount":   true,
	"eth_getTransactionReceipt": true,
	"eth_maxPriorityFeePerGas":  true,
	"eth_sendRawTransaction":    true,
	"net_version":               true,
}

// rpcCall is one JSON-RPC call. Decoding into it and encoding it again leaves
// one lower-case key of each kind, so the node sees the method checked here.
type rpcCall struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// rpcError is a refusal, answered in place of the whole request.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// filterRPC checks a request body, one call or a batch, and returns it
// re-encoded. One refused call refuses the whole batch. The returned ID is the
// single call's, or nil. Messages never echo the request.
func filterRPC(body []byte) ([]byte, json.RawMessage, *rpcError) {
	if !json.Valid(body) {
		return nil, nil, &rpcError{rpcParseError, "parse error"}
	}
	var out any
	var id json.RawMessage
	if bytes.TrimLeft(body, " \t\r\n")[0] == '[' {
		var raws []json.RawMessage
		if err := json.Unmarshal(body, &raws); err != nil || len(raws) == 0 {
			return nil, nil, &rpcError{rpcInvalidRequest, "invalid request"}
		}
		if len(raws) > maxRPCBatch {
			return nil, nil, &rpcError{rpcInvalidRequest, "batch too large"}
		}
		calls := make([]*rpcCall, len(raws))
		for i, raw := range raws {
			call, refused := checkCall(raw)
			if refused != nil {
				return nil, nil, refused
			}
			calls[i] = call
		}
		out = calls
	} else {
		call, refused := checkCall(body)
		if call != nil {
			id = call.ID
		}
		if refused != nil {
			return nil, id, refused
		}
		out = call
	}
	enc, err := json.Marshal(out)
	if err != nil {
		return nil, id, &rpcError{rpcInvalidRequest, "invalid request"}
	}
	return enc, id, nil
}

// checkCall decodes one call and checks its method. The call is returned with
// a refused method too, so that the answer can carry its ID.
func checkCall(raw json.RawMessage) (*rpcCall, *rpcError) {
	invalid := &rpcError{rpcInvalidRequest, "invalid request"}
	var call rpcCall
	if err := json.Unmarshal(raw, &call); err != nil || call.Version != "2.0" || call.Method == "" {
		return nil, invalid
	}
	// An ID is a string, a number or null; params are an array or an object.
	if len(call.ID) > 0 && bytes.IndexByte([]byte("[{tf"), call.ID[0]) >= 0 {
		return nil, invalid
	}
	if len(call.Params) > 0 && call.Params[0] != '[' && call.Params[0] != '{' {
		return nil, invalid
	}
	if !rpcMethods[call.Method] {
		return &call, &rpcError{rpcMethodNotFound, "method not allowed"}
	}
	return &call, nil
}

// allowRPC passes only allowed JSON-RPC calls to next, re-encoded and with
// fixed headers (so no Upgrade, Content-Encoding or cookie reaches the node).
func allowRPC(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRPCBody))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				writeError(w, http.StatusRequestEntityTooLarge, "request too large")
				return
			}
			writeError(w, http.StatusBadRequest, "unreadable request")
			return
		}
		enc, id, refused := filterRPC(body)
		if refused != nil {
			writeRPCError(w, id, refused)
			return
		}
		out := r.Clone(r.Context())
		out.URL.RawQuery = ""
		out.Header = http.Header{
			"Accept":         {"application/json"},
			"Content-Type":   {"application/json"},
			"Content-Length": {strconv.Itoa(len(enc))},
		}
		out.Trailer = nil
		out.TransferEncoding = nil
		out.Body = io.NopCloser(bytes.NewReader(enc))
		out.ContentLength = int64(len(enc))
		next.ServeHTTP(w, out)
	})
}

// writeRPCError answers 200, as JSON-RPC nodes do: clients retry other codes.
func writeRPCError(w http.ResponseWriter, id json.RawMessage, refused *rpcError) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   *rpcError       `json:"error"`
	}{"2.0", id, refused})
}
