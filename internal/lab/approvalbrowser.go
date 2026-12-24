package lab

import (
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/giantswarm/agentlab/internal/config"
)

// approvalLinkPattern finds the approval page in a refusal of muster's.
var approvalLinkPattern = regexp.MustCompile(`https://[^\s"]+/approvals/[A-Za-z0-9_-]+`)

// approvalLinkOf is the approval page err names when muster asks the person
// about a call, "" for any other error.
func approvalLinkOf(err error) string {
	if err == nil || !strings.Contains(err.Error(), "approval_required") {
		return ""
	}
	return approvalLinkPattern.FindString(err.Error())
}

// callServerJSONApproved calls tool on the session; when muster asks the
// person about the call, user approves it on muster's page and the same call
// runs once more.
func callServerJSONApproved(session *musterSession, user *config.User, tool string, arguments map[string]any, out any) error {
	err := session.callServerJSON(tool, arguments, out)
	link := approvalLinkOf(err)
	if link == "" {
		return err
	}
	if err := approveInBrowser(link, user); err != nil {
		return fmt.Errorf("approving %s: %w", tool, err)
	}
	return session.callServerJSON(tool, arguments, out)
}

func approveInBrowser(link string, user *config.User) error {
	transport, err := labTLSTransport()
	if err != nil {
		return err
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return err
	}
	browser := &http.Client{Jar: jar, Transport: transport, Timeout: time.Minute}
	response, err := browser.Get(link)
	if err != nil {
		return err
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		return err
	}
	if local := localConnectorLink(response.Request.URL, body); local != "" && !strings.Contains(response.Request.URL.Path, "/auth/local") {
		response, err = browser.Get(local)
		if err != nil {
			return err
		}
		_, err = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if err != nil {
			return err
		}
	}
	if !strings.Contains(response.Request.URL.Path, "/auth/local") {
		return fmt.Errorf("browser approval did not reach Dex's sign-in page")
	}
	response, err = browser.PostForm(response.Request.URL.String(), url.Values{consentLoginParam: {user.Email}, passwordParam: {user.Password}})
	if err != nil {
		return err
	}
	body, err = io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK || !strings.HasPrefix(response.Request.URL.Path, "/approvals/") {
		return fmt.Errorf("browser sign-in did not return to the approval page: HTTP %d", response.StatusCode)
	}
	token := regexp.MustCompile(`name="token" value="([^"]+)"`).FindSubmatch(body)
	if len(token) != 2 {
		return fmt.Errorf("browser approval page has no decision form token")
	}
	request, err := http.NewRequest(http.MethodPost, link, strings.NewReader(url.Values{"token": {string(token[1])}, consentDecisionParam: {approvalDecisionApprove}}.Encode()))
	if err != nil {
		return err
	}
	page, err := url.Parse(link)
	if err != nil {
		return err
	}
	request.Header.Set("Origin", page.Scheme+"://"+page.Host)
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err = browser.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("browser decision returned HTTP %d", response.StatusCode)
	}
	return nil
}
