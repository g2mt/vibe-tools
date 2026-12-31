package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestLoadConfigSelectsOnlyJSONEngine(t *testing.T) {
	input := `embedding:
  lm_host: https://embeddings.example
  lm_query_prefix: "Search: "
  lm_doc_prefix: "Document: "
  lm_threshold: 0.5
engines:
  - engine: xpath
    search_url: 47
  - name: local
    shortcut: local
    base_url: http://ignored.example
    weight: 0.6
    engine: json_engine
    search_url: 'https://search.example/search?q={query}&format=json'
    paging: false
    results_query: documents
    url_query: url
    title_query: title
    content_query: metadata/description
    thumbnail_query: false
`
	settings, err := loadConfig(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if settings.Name != "local" {
		t.Fatalf("expected selected engine name local, got %q", settings.Name)
	}
	if settings.SearchURL != "https://search.example/search?q={query}&format=json" {
		t.Fatalf("unexpected search URL: %q", settings.SearchURL)
	}
	if settings.ContentQuery != "metadata/description" {
		t.Fatalf("unexpected content query: %q", settings.ContentQuery)
	}
	if settings.ThumbnailQuery != "" {
		t.Fatalf("false thumbnail_query should disable thumbnails, got %q", settings.ThumbnailQuery)
	}
	if settings.Embedding.LMHost != "https://embeddings.example" || settings.Embedding.LMQueryPrefix != "Search: " || settings.Embedding.LMDocPrefix != "Document: " || settings.Embedding.LMThreshold == nil || *settings.Embedding.LMThreshold != 0.5 {
		t.Fatalf("unexpected embedding config: %#v", settings.Embedding)
	}
}

func TestLoadConfigSelectsAllJSONEnginesInOrder(t *testing.T) {
	input := `engines:
  - engine: xpath
    search_url: 47
  - name: local
    engine: json_engine
    search_url: 'https://one.example/search?q={query}'
    url_query: url
    title_query: title
  - name: other
    engine: json_engine
    search_url: 'https://two.example/search?q={query}'
    url_query: url
    title_query: title
`
	settings, err := loadConfig(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	engines := settings.configuredEngines()
	if len(engines) != 2 {
		t.Fatalf("expected two json_engine configs, got %d", len(engines))
	}
	if engines[0].Name != "local" || engines[1].Name != "other" {
		t.Fatalf("expected engine order [local other], got [%s %s]", engines[0].Name, engines[1].Name)
	}
}

func TestSearchHandlerBuildsUpstreamRequestAndMapsResults(t *testing.T) {
	var receivedQuery string
	var receivedPage string
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		receivedQuery = request.URL.Query().Get("q")
		receivedPage = request.URL.Query().Get("page")
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"documents":[{"title":"<b>Example</b>","url":"https://result.example/","metadata":{"description":"A result"},"preview":"/preview.jpg"}]}`))
	}))
	defer upstream.Close()

	pageSize := 1
	settings := engineSettings{
		Name:            "local",
		SearchURL:       upstream.URL + "/search?q={query}&page={pageno}",
		Paging:          true,
		PageSize:        &pageSize,
		ResultsQuery:    "documents",
		URLQuery:        "url",
		TitleQuery:      "title",
		ContentQuery:    "metadata/description",
		ThumbnailQuery:  "preview",
		ThumbnailPrefix: "https://images.example",
		TitleHTMLToText: true,
	}
	handler := newSearchHandler(settings, newUpstreamClient())
	request := httptest.NewRequest(http.MethodGet, "/search?q=privacy+search&format=json&pageno=2", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", response.Code, response.Body.String())
	}
	if receivedQuery != "privacy search" || receivedPage != "2" {
		t.Fatalf("unexpected upstream parameters q=%q page=%q", receivedQuery, receivedPage)
	}
	var result searchResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Results) != 1 {
		t.Fatalf("expected one result, got %d", len(result.Results))
	}
	mapped := result.Results[0]
	if mapped.Title != "Example" || mapped.URL != "https://result.example/" {
		t.Fatalf("unexpected mapped result: %#v", mapped)
	}
	if mapped.Content != "A result" || mapped.Engine != "local" {
		t.Fatalf("unexpected content/source fields: %#v", mapped)
	}
	if mapped.Thumbnail != "https://images.example/preview.jpg" {
		t.Fatalf("thumbnail prefix was not applied: %q", mapped.Thumbnail)
	}
}

func TestSearchHandlerCombinesJSONEngineResultsInSettingsOrder(t *testing.T) {
	var calls []string
	makeUpstream := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			calls = append(calls, name)
			_, _ = fmt.Fprintf(writer, `{"documents":[{"title":%q,"url":%q}]}`, name, "https://"+name+".example/")
		}))
	}
	local := makeUpstream("local")
	defer local.Close()
	other := makeUpstream("other")
	defer other.Close()

	settings := engineSettings{Engines: []engineSettings{
		{Name: "local", SearchURL: local.URL + "/search?q={query}", ResultsQuery: "documents", URLQuery: "url", TitleQuery: "title"},
		{Name: "other", SearchURL: other.URL + "/search?q={query}", ResultsQuery: "documents", URLQuery: "url", TitleQuery: "title"},
	}}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/search?q=term", nil)
	newSearchHandler(settings, newUpstreamClient()).ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", response.Code, response.Body.String())
	}
	if strings.Join(calls, ",") != "local,other" {
		t.Fatalf("expected upstream calls in settings order, got %v", calls)
	}
	var result searchResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Results) != 2 || result.Results[0].Engine != "local" || result.Results[1].Engine != "other" {
		t.Fatalf("expected results in engine order, got %#v", result.Results)
	}
}

func TestSearchHandlerSkipsFailingEngine(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte(`{"documents":[{"title":"Working","url":"https://working.example/"}]}`))
	}))
	defer upstream.Close()

	settings := engineSettings{Engines: []engineSettings{
		{Name: "broken", SearchURL: "http://127.0.0.1:1/search?q={query}", ResultsQuery: "documents", URLQuery: "url", TitleQuery: "title"},
		{Name: "local", SearchURL: upstream.URL + "/search?q={query}", ResultsQuery: "documents", URLQuery: "url", TitleQuery: "title"},
	}}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/search?q=term", nil)
	newSearchHandler(settings, newUpstreamClient()).ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", response.Code, response.Body.String())
	}
	var result searchResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Results) != 1 || result.Results[0].Engine != "local" {
		t.Fatalf("expected results from the working engine only, got %#v", result.Results)
	}
}

func TestSearchHandlerReturnsEmptyResultsWhenAllEnginesFail(t *testing.T) {
	settings := engineSettings{Engines: []engineSettings{
		{Name: "broken", SearchURL: "http://127.0.0.1:1/search?q={query}", ResultsQuery: "documents", URLQuery: "url", TitleQuery: "title"},
		{Name: "also-broken", SearchURL: "http://127.0.0.1:1/search?q={query}", ResultsQuery: "documents", URLQuery: "url", TitleQuery: "title"},
	}}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/search?q=term", nil)
	newSearchHandler(settings, newUpstreamClient()).ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", response.Code, response.Body.String())
	}
	if body := strings.TrimSpace(response.Body.String()); body != `{"results":[]}` {
		t.Fatalf("expected an empty results array, got %q", body)
	}
}

func TestSearchHandlerReranksResultsWithEmbeddings(t *testing.T) {
	var receivedInputs []string
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/search":
			_, _ = writer.Write([]byte(`{"documents":[{"title":"First","url":"https://first.example/","content":"not relevant"},{"title":"Second","url":"https://second.example/","content":"relevant"}]}`))
		case "/embedding-model/v1/embeddings":
			if request.Method != http.MethodPost {
				t.Errorf("expected POST for embeddings, got %s", request.Method)
			}
			var body struct {
				Input []string `json:"input"`
			}
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				t.Errorf("decode embedding request: %v", err)
			}
			receivedInputs = body.Input
			_, _ = writer.Write([]byte(`{"data":[{"index":2,"embedding":[1,0]},{"index":0,"embedding":[1,0]},{"index":1,"embedding":[0,1]}]}`))
		default:
			t.Errorf("unexpected request path %q", request.URL.Path)
			http.NotFound(writer, request)
		}
	}))
	defer upstream.Close()

	settings := engineSettings{
		SearchURL:    upstream.URL + "/search?q={query}",
		ResultsQuery: "documents",
		URLQuery:     "url",
		TitleQuery:   "title",
		ContentQuery: "content",
		Embedding: embeddingSettings{
			LMHost:        upstream.URL + "/embedding-model",
			LMQueryPrefix: "Search: ",
			LMDocPrefix:   "Document: ",
		},
	}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/search?q=term", nil)
	newSearchHandler(settings, newUpstreamClient()).ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", response.Code, response.Body.String())
	}
	if len(receivedInputs) != 3 || receivedInputs[0] != "Search: term" || !strings.Contains(receivedInputs[1], "Document: First first.example") {
		t.Fatalf("unexpected embedding inputs: %#v", receivedInputs)
	}
	var result searchResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Results) != 2 || result.Results[0].Title != "Second" || result.Results[1].Title != "First" {
		t.Fatalf("expected embedding-ranked results [Second First], got %#v", result.Results)
	}
}

func TestSanitizeEmbeddingTextKeepsOnlyLatinCJKAndDigits(t *testing.T) {
	input := "Привет 世界! こんにちは カタカナ 한국어 注音 Go 1.22 🚀 café"
	expected := "世界 こんにちは カタカナ 한국어 注音 Go 1 22 café"
	if actual := sanitizeEmbeddingText(input); actual != expected {
		t.Fatalf("expected %q, got %q", expected, actual)
	}
}

func TestRerankResultsFiltersEmbeddingDistanceAboveThreshold(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":[1,0]},{"index":2,"embedding":[0,1]}]}`))
	}))
	defer upstream.Close()

	threshold := 0.5
	results := []searchResult{
		{Title: "Relevant", URL: "https://relevant.example/"},
		{Title: "Unrelated", URL: "https://unrelated.example/"},
	}
	actual := rerankResults(context.Background(), newUpstreamClient(), embeddingSettings{
		LMHost:      upstream.URL + "/embedding-model",
		LMThreshold: &threshold,
	}, "query", results)
	if len(actual) != 1 || actual[0].Title != "Relevant" {
		t.Fatalf("expected only the result within the embedding distance threshold, got %#v", actual)
	}
}

func TestRerankResultsFiltersSingleEmbeddingAboveThreshold(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":[0,1]}]}`))
	}))
	defer upstream.Close()

	threshold := 0.5
	results := []searchResult{{Title: "Unrelated", URL: "https://unrelated.example/"}}
	actual := rerankResults(context.Background(), newUpstreamClient(), embeddingSettings{
		LMHost:      upstream.URL + "/embedding-model",
		LMThreshold: &threshold,
	}, "query", results)
	if len(actual) != 0 {
		t.Fatalf("expected the single result to be filtered by embedding distance, got %#v", actual)
	}
}

func TestTemplateValuesEncodeURLQueryAndMapFilters(t *testing.T) {
	settings := engineSettings{
		Paging:           true,
		TimeRangeSupport: true,
		TimeRangeMap:     map[string]scalarValue{"week": "168"},
		TimeRangeURL:     "&hours={time_range_val}",
		SafeSearch:       true,
		SafeSearchMap:    map[int]string{2: "&filter=strict"},
	}
	pageSize := 10
	settings.PageSize = &pageSize
	values := (&searchHandler{settings: settings}).templateValues(url.Values{
		"q":          {"two words"},
		"language":   {"en-US"},
		"pageno":     {"3"},
		"time_range": {"week"},
		"safesearch": {"2"},
	})
	if values["query"] != "two+words" || values["lang"] != "en" || values["pageno"] != "21" {
		t.Fatalf("unexpected query substitutions: %#v", values)
	}
	if values["time_range"] != "&hours=168" || values["safe_search"] != "&filter=strict" {
		t.Fatalf("unexpected filter substitutions: %#v", values)
	}
}

func TestSearchHandlerTruncatesContentWithMaxDescLen(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"documents":[{"title":"Result","url":"https://example.com/","content":"This is a very long description that should be truncated because it exceeds the maximum description length configured"}]}`))
	}))
	defer upstream.Close()

	maxLen := 20
	settings := engineSettings{
		MaxDescLen:   maxLen,
		SearchURL:    upstream.URL + "/search?q={query}",
		ResultsQuery: "documents",
		URLQuery:     "url",
		TitleQuery:   "title",
		ContentQuery: "content",
	}
	handler := newSearchHandler(settings, newUpstreamClient())
	request := httptest.NewRequest(http.MethodGet, "/search?q=test", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", response.Code, response.Body.String())
	}
	var result searchResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Results) != 1 {
		t.Fatalf("expected one result, got %d", len(result.Results))
	}
	content := result.Results[0].Content
	if len([]rune(content)) != maxLen+3 {
		t.Fatalf("expected content length %d (maxDescLen + ...), got %d: %q", maxLen+3, len([]rune(content)), content)
	}
	if !strings.HasSuffix(content, "...") {
		t.Fatalf("expected content to end with '...', got %q", content)
	}
}

func TestSearchHandlerMaxDescLenZeroDoesNotTruncate(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"documents":[{"title":"Result","url":"https://example.com/","content":"A long description that should remain intact"}]}`))
	}))
	defer upstream.Close()

	settings := engineSettings{
		MaxDescLen:   0,
		SearchURL:    upstream.URL + "/search?q={query}",
		ResultsQuery: "documents",
		URLQuery:     "url",
		TitleQuery:   "title",
		ContentQuery: "content",
	}
	handler := newSearchHandler(settings, newUpstreamClient())
	request := httptest.NewRequest(http.MethodGet, "/search?q=test", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", response.Code, response.Body.String())
	}
	var result searchResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Results) != 1 {
		t.Fatalf("expected one result, got %d", len(result.Results))
	}
	if result.Results[0].Content != "A long description that should remain intact" {
		t.Fatalf("expected content to be unchanged, got %q", result.Results[0].Content)
	}
}

func TestSearchHandlerMaxDescLenShortContentNotTruncated(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"documents":[{"title":"Result","url":"https://example.com/","content":"Short"}]}`))
	}))
	defer upstream.Close()

	maxLen := 100
	settings := engineSettings{
		MaxDescLen:   maxLen,
		SearchURL:    upstream.URL + "/search?q={query}",
		ResultsQuery: "documents",
		URLQuery:     "url",
		TitleQuery:   "title",
		ContentQuery: "content",
	}
	handler := newSearchHandler(settings, newUpstreamClient())
	request := httptest.NewRequest(http.MethodGet, "/search?q=test", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", response.Code, response.Body.String())
	}
	var result searchResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Results) != 1 {
		t.Fatalf("expected one result, got %d", len(result.Results))
	}
	if result.Results[0].Content != "Short" {
		t.Fatalf("expected content to be unchanged, got %q", result.Results[0].Content)
	}
}

func TestRenderTemplateSupportsEscapedBraces(t *testing.T) {
	actual, err := renderTemplate(`{{"query":"{query}"}}`, map[string]string{"query": "term"})
	if err != nil {
		t.Fatal(err)
	}
	if actual != `{"query":"term"}` {
		t.Fatalf("unexpected formatted body: %q", actual)
	}
	if _, err := renderTemplate("{unknown}", map[string]string{}); err == nil {
		t.Fatal("expected unknown fields to fail")
	}
}

func TestSearchHandlerRejectsOtherPathsAndMethods(t *testing.T) {
	handler := newSearchHandler(engineSettings{}, newUpstreamClient())
	for _, test := range []struct {
		method string
		path   string
		want   int
	}{
		{method: http.MethodGet, path: "/", want: http.StatusNotFound},
		{method: http.MethodPost, path: "/search", want: http.StatusMethodNotAllowed},
	} {
		t.Run(fmt.Sprintf("%s %s", test.method, test.path), func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(test.method, test.path, nil))
			if response.Code != test.want {
				t.Fatalf("expected HTTP %d, got %d", test.want, response.Code)
			}
		})
	}
}
