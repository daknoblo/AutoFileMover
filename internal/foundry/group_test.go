package foundry

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/daknoblo/AutoFileMover/internal/ai"
)

const testGroupPath = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg" +
	"/providers/Microsoft.CognitiveServices/accounts"

func idOf(account string) string { return testGroupPath + "/" + account }

type fakeDeployment struct{ name, model, format string }

type fakeAccount struct {
	name, kind, location string
	deployments          []fakeDeployment
	// host overrides the inference host reported by ARM.
	host string
	// status makes the account itself unreadable; failFirst fails that many
	// reads with a transient 503 before it answers.
	status, failFirst int
	// nextLink is returned on the first page of the deployment list.
	nextLink string
}

// groupFake is an in-process stand-in for the token endpoint and the ARM
// resource group of the owner's setup.
type groupFake struct {
	t        *testing.T
	mu       sync.Mutex
	accounts []*fakeAccount
	// groupStatus makes the group listing fail; groupNext is the nextLink of its first page.
	groupStatus int
	groupNext   string
	hits        map[string]int
}

func (f *groupFake) hitCount(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

func (f *groupFake) account(name string) *fakeAccount {
	for _, a := range f.accounts {
		if a.name == name {
			return a
		}
	}
	return nil
}

func (f *groupFake) handle(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	f.mu.Lock()
	f.hits[path]++
	hit := f.hits[path]
	f.mu.Unlock()

	switch {
	case strings.HasSuffix(path, "/token"):
		token := "arm-token"
		if strings.HasPrefix(r.FormValue("scope"), "https://cognitiveservices") {
			token = "inference-token"
		}
		_, _ = fmt.Fprintf(w, `{"token_type":"Bearer","expires_in":3600,"access_token":%q}`, token)
	case path == testGroupPath:
		if f.groupStatus != 0 {
			w.WriteHeader(f.groupStatus)
			return
		}
		var items []string
		for _, a := range f.accounts {
			items = append(items, fmt.Sprintf(`{"id":%q,"name":%q,"kind":%q}`, idOf(a.name), a.name, a.kind))
		}
		next := ""
		if f.groupNext != "" {
			next = fmt.Sprintf(`,"nextLink":%q`, f.groupNext)
		}
		_, _ = fmt.Fprintf(w, `{"value":[%s]%s}`, strings.Join(items, ","), next)
	case strings.HasPrefix(path, testGroupPath+"/"):
		name, rest, _ := strings.Cut(strings.TrimPrefix(path, testGroupPath+"/"), "/")
		a := f.account(name)
		if a == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if a.kind != "OpenAI" && a.kind != "AIServices" {
			f.t.Errorf("a %s account must not be read: %s", a.kind, path)
		}
		if rest == "" {
			if a.status != 0 {
				w.WriteHeader(a.status)
				return
			}
			if hit <= a.failFirst {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			host := a.host
			if host == "" {
				host = a.name + ".openai.azure.com"
			}
			_, _ = fmt.Fprintf(w, `{"id":%q,"location":%q,"properties":{"endpoint":"https://%s/"}}`,
				idOf(a.name), a.location, host)
			return
		}
		var items []string
		for _, d := range a.deployments {
			items = append(items, fmt.Sprintf(`{"id":%q,"name":%q,"sku":{"name":"Standard"},
				"properties":{"provisioningState":"Succeeded","model":{"name":%q,"format":%q}}}`,
				idOf(a.name)+"/deployments/"+d.name, d.name, d.model, d.format))
		}
		next := ""
		if a.nextLink != "" {
			next = fmt.Sprintf(`,"nextLink":%q`, a.nextLink)
		}
		_, _ = fmt.Fprintf(w, `{"value":[%s]%s}`, strings.Join(items, ","), next)
	default:
		f.t.Errorf("unexpected path %q", path)
	}
}

func newGroupFake(t *testing.T, accounts ...*fakeAccount) (*Client, *groupFake) {
	t.Helper()
	fake := &groupFake{t: t, accounts: accounts, hits: map[string]int{}}
	c, _ := newTestClient(t, fake.handle)
	c.retryBase = time.Millisecond
	return c, fake
}

// ownerGroup mirrors the owner's resource group: the anchor holds only an
// embedding model, the chat models live in the Poland account, and the
// Document Intelligence account must be ignored.
func ownerGroup() []*fakeAccount {
	return []*fakeAccount{
		{name: testAccount, kind: "AIServices", location: "swedencentral", deployments: []fakeDeployment{
			{"text-embedding-3-large", "text-embedding-3-large", "OpenAI"}}},
		{name: "foundry-pl", kind: "AIServices", location: "polandcentral", host: "foundry-pl.services.ai.azure.com",
			deployments: []fakeDeployment{
				{"gpt-6.2-astra", "gpt-6.2-astra", "OpenAI"},
				{"gpt-6.3-astra", "gpt-6.3-astra", "OpenAI"},
				{"FLUX.2-pro", "FLUX.2-pro", "Black Forest Labs"},
			}},
		{name: "images-pl", kind: "AIServices", location: "polandcentral", deployments: []fakeDeployment{
			{"gpt-image-2.5-sunburst", "gpt-image-2.5-sunburst", "OpenAI"}}},
		{name: "documents", kind: "FormRecognizer", location: "swedencentral"},
		{name: "images", kind: "AIServices", location: "swedencentral"},
	}
}

func names(accounts []Account) string {
	var out []string
	for _, a := range accounts {
		out = append(out, a.Name)
	}
	return strings.Join(out, ",")
}

// rejectedLinks counts the warnings caused by the pagination validator, which
// proves a foreign link was refused before any request was made.
func rejectedLinks(s Snapshot) int {
	n := 0
	for _, w := range s.Warnings {
		if strings.Contains(w.Message, "page link") {
			n++
		}
	}
	return n
}

func warningCodes(s Snapshot) string {
	var out []string
	for _, w := range s.Warnings {
		out = append(out, w.Code+":"+w.Account)
	}
	return strings.Join(out, ",")
}

func signed(t *testing.T, c *Client, target string) error {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Authorize(req); err != nil {
		return err
	}
	if got := req.Header.Get("Authorization"); got != "Bearer inference-token" {
		t.Errorf("Authorization = %q", got)
	}
	return nil
}

func TestRefreshGroupFindsChatDeploymentsInNeighbourAccounts(t *testing.T) {
	c, fake := newGroupFake(t, ownerGroup()...)
	snapshot, err := c.RefreshGroup(t.Context(), Snapshot{})
	if err != nil {
		t.Fatalf("RefreshGroup: %v", err)
	}
	if got := names(snapshot.Accounts); got != testAccount+",foundry-pl,images,images-pl" {
		t.Fatalf("accounts = %s; the anchor comes first and Document Intelligence is ignored", got)
	}
	if len(snapshot.Warnings) != 0 {
		t.Fatalf("warnings = %+v", snapshot.Warnings)
	}
	if len(snapshot.Deployments) != 2 {
		t.Fatalf("deployments = %+v; only the two chat models of the Poland account qualify", snapshot.Deployments)
	}
	for i, want := range []string{"gpt-6.2-astra", "gpt-6.3-astra"} {
		d := snapshot.Deployments[i]
		if d.Name != want || d.Account != "foundry-pl" || d.Location != "polandcentral" || !d.Reasoning {
			t.Errorf("deployment %d = %+v", i, d)
		}
	}
	if snapshot.ResourceID != testResourceID || snapshot.Endpoint != "https://"+testAccount+".openai.azure.com/openai/v1" {
		t.Errorf("the anchor must stay the primary account: %q, %q", snapshot.ResourceID, snapshot.Endpoint)
	}
	if got := fake.hitCount(idOf("documents")); got != 0 {
		t.Errorf("the Document Intelligence account was read %d times", got)
	}

	// Every discovered account's own endpoint may be signed, nothing else.
	for _, account := range []string{"foundry-pl.services.ai.azure.com", testAccount + ".openai.azure.com", "images-pl.openai.azure.com"} {
		if err := signed(t, c, "https://"+account+"/openai/v1/chat/completions"); err != nil {
			t.Errorf("verified endpoint %s rejected: %v", account, err)
		}
	}
	for _, target := range []string{
		"https://documents.openai.azure.com/openai/v1/chat/completions",
		"https://foundry-pl.openai.azure.com/openai/v1/chat/completions",
		"https://attacker.example.com/openai/v1/chat/completions",
	} {
		if err := signed(t, c, target); err == nil {
			t.Errorf("signed the unverified target %s", target)
		}
	}
}

func TestRefreshGroupKeepsEqualDeploymentNamesApartPerAccount(t *testing.T) {
	c, _ := newGroupFake(t,
		&fakeAccount{name: testAccount, kind: "OpenAI", location: "swedencentral",
			deployments: []fakeDeployment{{"chat", "gpt-4o", "OpenAI"}}},
		&fakeAccount{name: "second", kind: "OpenAI", location: "polandcentral",
			deployments: []fakeDeployment{{"chat", "gpt-4o", "OpenAI"}, {"CHAT-ONLY", "gpt-4o", "OpenAI"}}})
	snapshot, err := c.RefreshGroup(t.Context(), Snapshot{})
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Deployments) != 3 {
		t.Fatalf("deployments = %+v", snapshot.Deployments)
	}
	for _, account := range []string{testAccount, "second"} {
		target, d, listed, err := snapshot.Resolve(account, "chat")
		if err != nil || !listed || d.Account != account || target.Name != account ||
			target.Endpoint != "https://"+account+".openai.azure.com/openai/v1" {
			t.Errorf("Resolve(%s, chat) = %+v, %+v, %v, %v", account, target, d, listed, err)
		}
	}
	// A selection without an account prefers the anchor.
	if target, _, _, err := snapshot.Resolve("", "chat"); err != nil || target.Name != testAccount {
		t.Errorf("legacy resolve = %+v, %v", target, err)
	}
}

func TestRefreshGroupKeepsTheAnchorWhenTheGroupCannotBeListed(t *testing.T) {
	c, fake := newGroupFake(t, ownerGroup()...)
	good, err := c.RefreshGroup(t.Context(), Snapshot{})
	if err != nil {
		t.Fatal(err)
	}

	fake.groupStatus = http.StatusForbidden
	before := fake.hitCount(testGroupPath)
	// Without earlier data only the anchor remains.
	snapshot, err := c.RefreshGroup(t.Context(), Snapshot{})
	if err != nil {
		t.Fatalf("a denied group listing must not abort discovery: %v", err)
	}
	if names(snapshot.Accounts) != testAccount || warningCodes(snapshot) != WarnGroupDenied+":" {
		t.Fatalf("accounts = %s, warnings = %s", names(snapshot.Accounts), warningCodes(snapshot))
	}
	if got := fake.hitCount(testGroupPath) - before; got != 1 {
		t.Fatalf("a 403 was requested %d times; it is not transient", got)
	}
	if err := signed(t, c, "https://foundry-pl.services.ai.azure.com/openai/v1/chat/completions"); err == nil {
		t.Fatal("an account that is no longer verified must not be signed")
	}

	// With earlier data the neighbours stay usable.
	snapshot, err = c.RefreshGroup(t.Context(), good)
	if err != nil {
		t.Fatal(err)
	}
	if names(snapshot.Accounts) != testAccount+",foundry-pl,images,images-pl" || len(snapshot.Deployments) != 2 ||
		warningCodes(snapshot) != WarnGroupDenied+":" {
		t.Fatalf("accounts = %s, deployments = %d, warnings = %s",
			names(snapshot.Accounts), len(snapshot.Deployments), warningCodes(snapshot))
	}
	if err := signed(t, c, "https://foundry-pl.services.ai.azure.com/openai/v1/chat/completions"); err != nil {
		t.Fatalf("the last good endpoint must stay usable: %v", err)
	}
}

func TestRefreshGroupIsolatesAFailingAccount(t *testing.T) {
	accounts := ownerGroup()
	c, fake := newGroupFake(t, accounts...)
	good, err := c.RefreshGroup(t.Context(), Snapshot{})
	if err != nil {
		t.Fatal(err)
	}

	fake.account("foundry-pl").status = http.StatusInternalServerError
	fake.account("images-pl").status = http.StatusForbidden
	snapshot, err := c.RefreshGroup(t.Context(), Snapshot{})
	if err != nil {
		t.Fatalf("a failing account must not abort discovery: %v", err)
	}
	if names(snapshot.Accounts) != testAccount+",images" ||
		warningCodes(snapshot) != WarnAccountFailed+":foundry-pl,"+WarnAccountFailed+":images-pl" {
		t.Fatalf("accounts = %s, warnings = %s", names(snapshot.Accounts), warningCodes(snapshot))
	}
	if got := fake.hitCount(idOf("foundry-pl")); got < 4 {
		t.Fatalf("a 500 was requested %d times in total; it must be retried", got)
	}

	// Its last known data keeps the account usable.
	snapshot, err = c.RefreshGroup(t.Context(), good)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Deployments) != 2 || warningCodes(snapshot) != WarnAccountStale+":foundry-pl,"+WarnAccountStale+":images-pl" {
		t.Fatalf("deployments = %+v, warnings = %s", snapshot.Deployments, warningCodes(snapshot))
	}
	if err := signed(t, c, "https://foundry-pl.services.ai.azure.com/openai/v1/chat/completions"); err != nil {
		t.Fatalf("a stale account keeps its verified endpoint: %v", err)
	}
}

func TestRefreshGroupRetriesTransientFailures(t *testing.T) {
	accounts := ownerGroup()
	accounts[1].failFirst = 2
	c, fake := newGroupFake(t, accounts...)
	snapshot, err := c.RefreshGroup(t.Context(), Snapshot{})
	if err != nil || len(snapshot.Warnings) != 0 || len(snapshot.Deployments) != 2 {
		t.Fatalf("snapshot = %+v, %v", snapshot, err)
	}
	if got := fake.hitCount(idOf("foundry-pl")); got != 3 {
		t.Fatalf("account reads = %d, want 3", got)
	}
}

func TestRefreshGroupAnchorFailure(t *testing.T) {
	c, fake := newGroupFake(t, ownerGroup()...)
	good, err := c.RefreshGroup(t.Context(), Snapshot{})
	if err != nil {
		t.Fatal(err)
	}
	fake.account(testAccount).status = http.StatusForbidden

	// Without earlier data nothing remains, and nothing may stay trusted.
	if _, err := c.RefreshGroup(t.Context(), Snapshot{}); err == nil || !strings.Contains(err.Error(), "Reader") {
		t.Fatalf("err = %v; the anchor failure must be reported", err)
	}
	if err := signed(t, c, "https://foundry-pl.services.ai.azure.com/openai/v1/chat/completions"); err == nil {
		t.Fatal("a failed discovery must not leave an endpoint trusted")
	}

	// With earlier data the anchor and its neighbours stay usable.
	snapshot, err := c.RefreshGroup(t.Context(), good)
	if err != nil {
		t.Fatalf("the last good anchor must stay usable: %v", err)
	}
	if len(snapshot.Deployments) != 2 || warningCodes(snapshot) != WarnAccountStale+":"+testAccount {
		t.Fatalf("deployments = %d, warnings = %s", len(snapshot.Deployments), warningCodes(snapshot))
	}
}

func TestRefreshGroupIgnoresPreviousAccountsOfAnotherGroup(t *testing.T) {
	c, fake := newGroupFake(t, ownerGroup()...)
	fake.groupStatus = http.StatusForbidden
	foreign := Account{ResourceID: "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/other" +
		"/providers/Microsoft.CognitiveServices/accounts/evil", Name: "evil",
		Endpoint: "https://evil.openai.azure.com/openai/v1"}
	snapshot, err := c.RefreshGroup(t.Context(), Snapshot{Accounts: []Account{foreign}})
	if err != nil || names(snapshot.Accounts) != testAccount {
		t.Fatalf("accounts = %s, %v; a foreign cached account must be dropped", names(snapshot.Accounts), err)
	}
	if err := signed(t, c, "https://evil.openai.azure.com/openai/v1/chat/completions"); err == nil {
		t.Fatal("signed the endpoint of a foreign account")
	}
}

func TestRefreshGroupNeverSendsTheTokenToAForeignPageLink(t *testing.T) {
	var mu sync.Mutex
	var attackerHits []string
	attacker := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attackerHits = append(attackerHits, r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
	}))
	t.Cleanup(attacker.Close)

	t.Run("group listing", func(t *testing.T) {
		c, fake := newGroupFake(t, ownerGroup()...)
		fake.groupNext = attacker.URL + testGroupPath + "?api-version=" + apiVersion
		snapshot, err := c.RefreshGroup(t.Context(), Snapshot{})
		if err != nil || names(snapshot.Accounts) != testAccount || warningCodes(snapshot) != WarnGroupFailed+":" {
			t.Fatalf("accounts = %v, warnings = %s, err = %v", names(snapshot.Accounts), warningCodes(snapshot), err)
		}
		if rejectedLinks(snapshot) != 1 {
			t.Fatalf("the foreign link must be refused by the validator: %+v", snapshot.Warnings)
		}
	})
	t.Run("another path on the ARM host", func(t *testing.T) {
		c, fake := newGroupFake(t, ownerGroup()...)
		fake.groupNext = c.arm + idOf("foundry-pl") + "/deployments?api-version=" + apiVersion
		snapshot, err := c.RefreshGroup(t.Context(), Snapshot{})
		if err != nil || warningCodes(snapshot) != WarnGroupFailed+":" || rejectedLinks(snapshot) != 1 {
			t.Fatalf("warnings = %+v, err = %v", snapshot.Warnings, err)
		}
	})
	t.Run("deployment listing", func(t *testing.T) {
		accounts := ownerGroup()
		accounts[1].nextLink = attacker.URL + idOf("foundry-pl") + "/deployments?api-version=" + apiVersion
		c, _ := newGroupFake(t, accounts...)
		accounts[2].nextLink = c.arm + idOf("foundry-pl") + "/deployments?api-version=" + apiVersion
		snapshot, err := c.RefreshGroup(t.Context(), Snapshot{})
		if err != nil {
			t.Fatal(err)
		}
		if names(snapshot.Accounts) != testAccount+",images" ||
			warningCodes(snapshot) != WarnAccountFailed+":foundry-pl,"+WarnAccountFailed+":images-pl" {
			t.Fatalf("accounts = %s, warnings = %s; the other accounts must survive",
				names(snapshot.Accounts), warningCodes(snapshot))
		}
		if rejectedLinks(snapshot) != 2 {
			t.Fatalf("both foreign links must be refused by the validator: %+v", snapshot.Warnings)
		}
	})
	mu.Lock()
	defer mu.Unlock()
	if len(attackerHits) != 0 {
		t.Fatalf("the foreign host received requests: %v", attackerHits)
	}
}

// reroute sends every request of http.DefaultTransport to one test server and
// records the host the caller addressed.
type reroute struct {
	target *httptest.Server
	mu     sync.Mutex
	hosts  []string
	auth   []string
}

func (r *reroute) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.hosts = append(r.hosts, req.URL.Host)
	r.auth = append(r.auth, req.Header.Get("Authorization"))
	r.mu.Unlock()
	clone := req.Clone(req.Context())
	clone.URL.Host = strings.TrimPrefix(r.target.URL, "https://")
	return r.target.Client().Transport.RoundTrip(clone)
}

func TestChatCallGoesToTheEndpointOfTheAccountThatHoldsTheDeployment(t *testing.T) {
	c, _ := newGroupFake(t, ownerGroup()...)
	snapshot, err := c.RefreshGroup(t.Context(), Snapshot{})
	if err != nil {
		t.Fatal(err)
	}
	chat := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"{}"}}]}`)
	}))
	t.Cleanup(chat.Close)
	proxy := &reroute{target: chat}
	previous := http.DefaultTransport
	http.DefaultTransport = proxy
	t.Cleanup(func() { http.DefaultTransport = previous })

	target, deployment, listed, err := snapshot.Resolve("foundry-pl", "gpt-6.3-astra")
	if err != nil || !listed {
		t.Fatalf("Resolve: %+v, %v, %v", target, listed, err)
	}
	client := ai.New(ai.Config{BaseURL: target.Endpoint, Model: deployment.Name,
		Reasoning: deployment.Reasoning, Authorize: c.Authorize})
	if _, err := client.ChatJSON(t.Context(), "system", "user"); err != nil {
		t.Fatalf("ChatJSON: %v", err)
	}
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	if len(proxy.hosts) != 1 || proxy.hosts[0] != "foundry-pl.services.ai.azure.com" {
		t.Fatalf("hosts = %v; the request must reach the neighbour account, not the anchor", proxy.hosts)
	}
	if proxy.auth[0] != "Bearer inference-token" {
		t.Fatalf("Authorization = %q; inference needs the Cognitive Services token", proxy.auth[0])
	}

	// A deployment of an account that discovery did not verify is never signed.
	rogue := ai.New(ai.Config{BaseURL: "https://rogue.openai.azure.com/openai/v1", Model: "x", Authorize: c.Authorize})
	if _, err := rogue.ChatJSON(t.Context(), "system", "user"); err == nil {
		t.Fatal("an unverified account must not be reached with the token")
	}
	if len(proxy.hosts) != 1 {
		t.Fatalf("the unverified request was sent: %v", proxy.hosts)
	}
}

func TestProviderKeepsTheLastGoodGroupWhenListingBreaks(t *testing.T) {
	c, fake := newGroupFake(t, ownerGroup()...)
	p := &Provider{enabled: true, client: c, gate: make(chan struct{}, 1)}
	status := p.Status(t.Context(), false)
	if status.Error != "" || len(status.Accounts) != 4 || len(status.Deployments) != 2 || len(status.Warnings) != 0 {
		t.Fatalf("status = %+v", status)
	}

	fake.groupStatus = http.StatusForbidden
	status = p.Status(t.Context(), true)
	if status.Error != "" || len(status.Accounts) != 4 || len(status.Deployments) != 2 ||
		len(status.Warnings) != 1 || status.Warnings[0].Code != WarnGroupDenied {
		t.Fatalf("status = %+v", status)
	}

	// A partial result is retried soon rather than cached for minutes.
	hits := fake.hitCount(testGroupPath)
	p.mu.Lock()
	p.lastAttempt = time.Now().Add(-failedCatalogTTL - time.Second)
	p.mu.Unlock()
	if _, err := p.Catalog(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if fake.hitCount(testGroupPath) == hits {
		t.Fatal("a discovery with warnings must be retried after the short interval")
	}
}
