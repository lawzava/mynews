// Command mynews-mcp is a local, newline-delimited MCP stdio server.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
)

const (
	rpcVersion    = "2.0"
	toolName      = "search_news"
	parseError    = -32700
	badRequest    = -32600
	unknownMethod = -32601
	badParams     = -32602
	feedPath      = "/feed.json"
	idKey         = "id"
	nameKey       = "name"
	toolsKey      = "tools"
	rpcKey        = "jsonrpc"
)

var errEndpoint = errors.New("use -url with an absolute HTTP(S) /feed.json URL without credentials, query or fragment")

func main() {
	endpoint := flag.String("url", "", "fixed MyNews feed.json URL")

	flag.Parse()

	err := serve(context.Background(), *endpoint, os.Stdin, os.Stdout)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)

		os.Exit(1)
	}
}

func validEndpoint(endpoint string) bool {
	address, err := url.Parse(endpoint)

	return err == nil && address.Hostname() != "" && address.User == nil && address.Fragment == "" &&
		address.RequestURI() == feedPath && (address.Scheme == "http" || address.Scheme == "https")
}

func serve(ctx context.Context, endpoint string, input io.Reader, output io.Writer) error {
	if !validEndpoint(endpoint) {
		return errEndpoint
	}

	var server adapter

	server.endpoint = endpoint
	scanner := bufio.NewScanner(input)
	encoder := json.NewEncoder(output)

	for scanner.Scan() {
		reply := server.handle(ctx, scanner.Bytes())
		if reply != nil {
			err := encoder.Encode(reply)
			if err != nil {
				return fmt.Errorf("writing MCP response: %w", err)
			}
		}
	}

	err := scanner.Err()
	if err != nil {
		return fmt.Errorf("reading MCP request: %w", err)
	}

	return nil
}

type request struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type object map[string]any

func failure(id json.RawMessage, code int, message string) object {
	return object{rpcKey: rpcVersion, idKey: id, "error": object{"code": code, "message": message}}
}

func (a *adapter) handle(ctx context.Context, line []byte) object {
	var req request

	if !json.Valid(line) {
		return failure(nil, parseError, "Parse error")
	}

	err := json.Unmarshal(line, &req)
	if err != nil || req.Version != rpcVersion || req.Method == "" {
		return failure(nil, badRequest, "Invalid Request")
	}

	if req.ID == nil {
		return nil // Notifications (including notifications/initialized) have no response.
	}

	return a.dispatch(ctx, &req)
}

func (a *adapter) dispatch(ctx context.Context, req *request) object {
	var result object

	switch req.Method {
	case "initialize":
		result = initialize(req.Params)
	case "ping":
		result = object{}
	case "tools/list":
		result = object{toolsKey: []object{searchTool()}}
	case "tools/call":
		args, valid := arguments(req.Params)
		if !valid {
			return failure(req.ID, badParams, "Invalid search_news arguments")
		}

		result = a.search(ctx, args)
	default:
		return failure(req.ID, unknownMethod, "Method not found")
	}

	return object{rpcKey: rpcVersion, idKey: req.ID, "result": result}
}

func initialize(params json.RawMessage) object {
	var init struct {
		Protocol string `json:"protocolVersion"`
	}

	const current = "2025-11-25"

	_ = json.Unmarshal(params, &init)

	switch init.Protocol {
	case "2024-11-05", "2025-03-26", "2025-06-18", current:
	default:
		init.Protocol = current
	}

	return object{
		"protocolVersion": init.Protocol, "capabilities": object{toolsKey: object{}},
		"serverInfo": object{nameKey: "mynews-mcp", "version": "1.0.0"},
	}
}
