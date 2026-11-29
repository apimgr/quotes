package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	terminal "github.com/apimgr/quotes/src/common/httputil"
)

func contentNegotiation(next http.Handler, registries ...*RouteRegistry) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isAPIRoute(r.URL.Path) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead || isMCPRoute(r.URL.Path) || strings.Contains(r.URL.Path, "/metrics") || !apiWantsText(r) {
				next.ServeHTTP(w, r)
				return
			}
			buffer := newResponseBuffer()
			next.ServeHTTP(buffer, r)
			if !strings.HasPrefix(buffer.header.Get("Content-Type"), "application/json") {
				copyResponse(w, buffer)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Vary", "Accept, User-Agent")
			w.WriteHeader(defaultStatus(buffer.status))
			var route Route
			if len(registries) != 0 && registries[0] != nil {
				route, _ = registries[0].routeFor(r)
			}
			_, _ = w.Write(formatAPIText(buffer.body, route))
			return
		}

		accept := strings.ToLower(r.Header.Get("Accept"))
		if strings.Contains(accept, "application/json") || (!strings.Contains(accept, "text/html") && !strings.Contains(accept, "text/plain") && isOurCLI(r.UserAgent())) {
			if apiPath, ok := frontendAPIPath(r.URL.Path); ok {
				clone := r.Clone(r.Context())
				urlCopy := *r.URL
				urlCopy.Path = apiPath
				urlCopy.RawPath = ""
				clone.URL = &urlCopy
				clone.Header = r.Header.Clone()
				clone.Header.Set("Accept", "application/json")
				next.ServeHTTP(w, clone)
				return
			}
		}
		if !frontendWantsText(r) {
			next.ServeHTTP(w, r)
			return
		}
		buffer := newResponseBuffer()
		next.ServeHTTP(buffer, r)
		if !strings.HasPrefix(buffer.header.Get("Content-Type"), "text/html") || buffer.status < 200 || buffer.status >= 300 {
			copyResponse(w, buffer)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Vary", "Accept, User-Agent")
		w.WriteHeader(defaultStatus(buffer.status))
		_, _ = w.Write([]byte(terminal.HTML2TextConverter(buffer.bodyString(), 80)))
	})
}

func noJSBrowser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isAPIRoute(r.URL.Path) || r.Method != http.MethodGet || !isTextBrowser(r.UserAgent()) {
			next.ServeHTTP(w, r)
			return
		}
		buffer := newResponseBuffer()
		next.ServeHTTP(buffer, r)
		if !strings.HasPrefix(buffer.header.Get("Content-Type"), "text/html") || buffer.status < 200 || buffer.status >= 300 {
			copyResponse(w, buffer)
			return
		}
		for key, values := range buffer.header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.Header().Set("Vary", "Accept, User-Agent")
		w.WriteHeader(defaultStatus(buffer.status))
		_, _ = w.Write([]byte(terminal.WithoutScripts(buffer.bodyString())))
	})
}

func isTextBrowser(userAgent string) bool {
	ua := strings.ToLower(userAgent)
	for _, marker := range []string{"lynx/", "w3m/", "links ", "links/", "elinks/", "browsh/", "carbonyl/", "netsurf"} {
		if strings.Contains(ua, marker) {
			return true
		}
	}
	return false
}

func isMCPRoute(path string) bool {
	return path == "/mcp" || path == "/api/mcp" || strings.HasSuffix(path, "/server/mcp")
}

func (b *responseBuffer) bodyString() string { return string(b.body) }

func defaultStatus(status int) int {
	if status == 0 {
		return http.StatusOK
	}
	return status
}

func isAPIRoute(path string) bool { return strings.HasPrefix(path, "/api/") }

func apiWantsText(r *http.Request) bool {
	if strings.HasSuffix(r.URL.Path, ".txt") {
		return true
	}
	accept := strings.ToLower(r.Header.Get("Accept"))
	if strings.Contains(accept, "application/json") {
		return false
	}
	if strings.Contains(accept, "text/plain") {
		return true
	}
	return isHTTPTool(r.UserAgent())
}

func frontendWantsText(r *http.Request) bool {
	accept := strings.ToLower(r.Header.Get("Accept"))
	if strings.Contains(accept, "application/json") || strings.Contains(accept, "text/html") {
		return false
	}
	if strings.Contains(accept, "text/plain") {
		return true
	}
	return isHTTPTool(r.UserAgent())
}

func isOurCLI(userAgent string) bool {
	return strings.HasPrefix(userAgent, "quotes-cli/")
}

func isHTTPTool(userAgent string) bool {
	ua := strings.ToLower(userAgent)
	for _, marker := range []string{"curl/", "wget/", "httpie/", "xh/", "hurl/", "libcurl/", "python-requests/", "python-urllib/", "python-httpx/", "aiohttp/", "urllib3/", "go-http-client/", "go-resty/", "fasthttp", "reqwest/", "ureq/", "hyper/", "axios/", "node-fetch/", "undici", "superagent/", "deno/", "bun/", "okhttp/", "apache-httpclient/", "java/", "guzzlehttp/", "libwww-perl/", "lwp-trivial/", "faraday", "dart/", "windowspowershell/", "postmanruntime/", "insomnia/", "bruno-runtime/", "k6/"} {
		if strings.Contains(ua, marker) {
			return true
		}
	}
	return strings.TrimSpace(userAgent) == ""
}

func frontendAPIPath(path string) (string, bool) {
	switch {
	case path == "/":
		return "/api/" + apiVersion, true
	case path == "/random":
		return "/api/" + apiVersion + "/quotes/random", true
	case strings.HasPrefix(path, "/quotes/"):
		return "/api/" + apiVersion + path, true
	case strings.HasPrefix(path, "/server/"):
		return "/api/" + apiVersion + path, true
	default:
		return "", false
	}
}

type orderedField struct {
	name  string
	value any
}

type orderedObject []orderedField

func formatAPIText(body []byte, routes ...Route) []byte {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	value, err := decodeOrdered(decoder)
	if err != nil {
		return append(bytes.TrimSpace(body), '\n')
	}
	envelope, _ := value.(orderedObject)
	if errorCode, ok := objectString(envelope, "error"); ok {
		message, _ := objectString(envelope, "message")
		return []byte("ERROR: " + errorCode + ": " + message + "\n")
	}
	data, hasData := objectValue(envelope, "data")
	if !hasData {
		data = value
	}
	route := Route{}
	if len(routes) != 0 {
		route = routes[0]
	}
	if route.Response != nil {
		data = orderTextValue(data, reflect.TypeOf(route.Response))
	}
	if route.Primary != "" {
		if object, ok := data.(orderedObject); ok {
			if primary, found := objectValue(object, route.Primary); found {
				return []byte(renderScalar(primary) + "\n")
			}
		}
	}
	if strings.HasSuffix(route.Path, "/server/healthz") {
		var output strings.Builder
		writeTextItem(&output, data, "")
		return []byte(strings.TrimRight(output.String(), "\n") + "\n")
	}
	message, hasMessage := objectString(envelope, "message")
	if !hasMessage {
		message = route.Message
	}
	if message == "" {
		message = defaultTextMessage(route.Method)
	}
	var output strings.Builder
	switch item := data.(type) {
	case []any:
		fmt.Fprintf(&output, "OK: %d items found\n", len(item))
		for _, entry := range item {
			writeTextItem(&output, entry, "")
		}
	case nil:
		output.WriteString("OK: " + message + "\n")
	case orderedObject:
		output.WriteString("OK: " + message + "\n")
		if len(item) != 0 {
			writeTextItem(&output, item, "")
		}
	default:
		output.WriteString("OK: " + message + "\n")
		writeTextItem(&output, item, "")
	}
	return []byte(strings.TrimRight(output.String(), "\n") + "\n")
}

func orderTextValue(value any, model reflect.Type) any {
	for model != nil && model.Kind() == reflect.Pointer {
		model = model.Elem()
	}
	if model == nil || model.Kind() == reflect.Interface {
		return value
	}
	switch typed := value.(type) {
	case orderedObject:
		if model.Kind() == reflect.Struct {
			ordered := make(orderedObject, 0, len(typed))
			used := make(map[string]bool, len(typed))
			for index := 0; index < model.NumField(); index++ {
				field := model.Field(index)
				if field.PkgPath != "" {
					continue
				}
				name := strings.Split(field.Tag.Get("json"), ",")[0]
				if name == "-" {
					continue
				}
				if name == "" {
					name = field.Name
				}
				for _, item := range typed {
					if item.name == name {
						ordered = append(ordered, orderedField{name: item.name, value: orderTextValue(item.value, field.Type)})
						used[name] = true
						break
					}
				}
			}
			for _, item := range typed {
				if !used[item.name] {
					ordered = append(ordered, item)
				}
			}
			return ordered
		}
		if model.Kind() == reflect.Map {
			for index := range typed {
				typed[index].value = orderTextValue(typed[index].value, model.Elem())
			}
		}
		return typed
	case []any:
		if model.Kind() == reflect.Slice || model.Kind() == reflect.Array {
			for index := range typed {
				typed[index] = orderTextValue(typed[index], model.Elem())
			}
		}
		return typed
	default:
		return value
	}
}

func decodeOrdered(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delim, isDelim := token.(json.Delim)
	if !isDelim {
		return token, nil
	}
	switch delim {
	case '{':
		object := orderedObject{}
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, fmt.Errorf("invalid JSON object key")
			}
			value, err := decodeOrdered(decoder)
			if err != nil {
				return nil, err
			}
			object = append(object, orderedField{name: key, value: value})
		}
		_, err := decoder.Token()
		return object, err
	case '[':
		array := []any{}
		for decoder.More() {
			value, err := decodeOrdered(decoder)
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		_, err := decoder.Token()
		return array, err
	default:
		return nil, fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
}

func objectValue(object orderedObject, key string) (any, bool) {
	for _, field := range object {
		if field.name == key {
			return field.value, true
		}
	}
	return nil, false
}

func objectString(object orderedObject, key string) (string, bool) {
	value, ok := objectValue(object, key)
	if !ok {
		return "", false
	}
	text, ok := value.(string)
	return text, ok
}

func defaultTextMessage(method string) string {
	switch strings.ToUpper(method) {
	case http.MethodGet, http.MethodHead:
		return "Retrieved successfully"
	case http.MethodPost:
		return "Created successfully"
	case http.MethodPut, http.MethodPatch:
		return "Updated successfully"
	case http.MethodDelete:
		return "Deleted successfully"
	default:
		return "OK"
	}
}

func writeTextItem(output *strings.Builder, value any, prefix string) {
	switch item := value.(type) {
	case orderedObject:
		for _, field := range item {
			name := field.name
			if prefix != "" {
				name = prefix + "." + name
			}
			writeTextItem(output, field.value, name)
		}
	case []any:
		if len(item) > 0 {
			if _, objects := item[0].(orderedObject); objects {
				for index, entry := range item {
					if index > 0 {
						output.WriteByte('\n')
					}
					writeTextItem(output, entry, "")
				}
				return
			}
			values := make([]string, 0, len(item))
			for _, entry := range item {
				values = append(values, renderScalar(entry))
			}
			writeTextField(output, prefix, strings.Join(values, ", "))
		}
	default:
		writeTextField(output, prefix, renderScalar(item))
	}
}

func writeTextField(output *strings.Builder, name, value string) {
	if name != "" {
		output.WriteString(name + ": ")
	}
	output.WriteString(value + "\n")
}

func renderScalar(value any) string {
	switch item := value.(type) {
	case nil:
		return ""
	case string:
		return item
	default:
		return fmt.Sprint(item)
	}
}
