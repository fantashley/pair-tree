package remote

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// A credentials file replaces Application Default Credentials for one
// GCS remote. See docs/DESIGN.md, "GCS backend", A credentials file per
// remote.

// ErrCredentialsFile is wrapped by every error about a remote's
// credentials file (*CredentialsFileError).
var ErrCredentialsFile = errors.New("credentials file")

// CredentialsFileError says what is wrong with a credentials file. It
// never holds the file's contents.
type CredentialsFileError struct {
	Path    string
	Problem string
	// Missing is set when the file doesn't exist.
	Missing bool
}

func (e *CredentialsFileError) Error() string {
	return fmt.Sprintf("credentials file %s %s", e.Path, e.Problem)
}

func (e *CredentialsFileError) Unwrap() error { return ErrCredentialsFile }

// Credential types a credentials file may have.
const (
	CredAuthorizedUser = "authorized_user"
	CredServiceAccount = "service_account"
	CredImpersonated   = "impersonated_service_account"
)

// maxCredentialsSize bounds what is read of a credentials file.
const maxCredentialsSize = 1 << 20

// credTokenURLs are the token endpoints a credentials file may name
// (none means the loader's default, oauth2.googleapis.com). Tests
// replace them.
var credTokenURLs = []string{
	"https://oauth2.googleapis.com/token",
	"https://accounts.google.com/o/oauth2/token",
}

// credImpersonationBase is where an impersonation URL must point: its
// path is v1/projects/-/serviceAccounts/SA:generateAccessToken. Tests
// replace it.
var credImpersonationBase = "https://iamcredentials.googleapis.com/"

var impersonationPath = regexp.MustCompile(`^v1/projects/-/serviceAccounts/[^/:?#]+:generateAccessToken$`)

// credFile holds the fields of a credentials file that are checked.
type credFile struct {
	Type         string          `json:"type"`
	Installed    json.RawMessage `json:"installed"`
	Web          json.RawMessage `json:"web"`
	ClientID     string          `json:"client_id"`
	ClientSecret string          `json:"client_secret"`
	RefreshToken string          `json:"refresh_token"`
	TokenURI     string          `json:"token_uri"`
	ClientEmail  string          `json:"client_email"`
	PrivateKey   string          `json:"private_key"`
	// Impersonation.
	ImpersonationURL string    `json:"service_account_impersonation_url"`
	Source           *credFile `json:"source_credentials"`
}

func present(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

// check returns what is wrong with f as a credentials file of one of the
// accepted types, or "".
func (f *credFile) check(nested bool) string {
	if present(f.Installed) || present(f.Web) {
		return "holds an OAuth client, which would start an interactive sign-in: use the file gcloud auth application-default login writes"
	}
	missing := func(fields ...string) string {
		return fmt.Sprintf("is a %s file without %s", f.Type, strings.Join(fields, " and "))
	}
	tokenURI := func() string {
		if f.TokenURI != "" && !slices.Contains(credTokenURLs, f.TokenURI) {
			return "names a token endpoint (token_uri) that isn't Google's"
		}
		return ""
	}
	switch f.Type {
	case CredAuthorizedUser:
		var none []string
		if f.ClientID == "" {
			none = append(none, "client_id")
		}
		if f.ClientSecret == "" {
			none = append(none, "client_secret")
		}
		if f.RefreshToken == "" {
			none = append(none, "refresh_token")
		}
		if len(none) > 0 {
			return missing(none...)
		}
		return tokenURI()
	case CredServiceAccount:
		if nested {
			break
		}
		var none []string
		if f.ClientEmail == "" {
			none = append(none, "client_email")
		}
		if f.PrivateKey == "" {
			none = append(none, "private_key")
		}
		if len(none) > 0 {
			return missing(none...)
		}
		return tokenURI()
	case CredImpersonated:
		if nested {
			break
		}
		if f.ImpersonationURL == "" {
			return missing("service_account_impersonation_url")
		}
		rest, ok := strings.CutPrefix(f.ImpersonationURL, credImpersonationBase)
		if !ok || !impersonationPath.MatchString(rest) {
			return "names an impersonation endpoint (service_account_impersonation_url) that isn't Google's IAM Credentials generateAccessToken"
		}
		if f.Source == nil {
			return missing("source_credentials")
		}
		if f.Source.Type != CredAuthorizedUser {
			return fmt.Sprintf("impersonates from source credentials of %s; only %s is accepted", typeName(f.Source.Type), CredAuthorizedUser)
		}
		if p := f.Source.check(true); p != "" {
			return "has source credentials that " + strings.TrimPrefix(p, "is ")
		}
		return ""
	case "":
		return "has no type: it isn't a Google credentials file"
	}
	if nested {
		return "are of " + typeName(f.Type)
	}
	return fmt.Sprintf("is of %s, which isn't accepted (only %s, %s, or %s over %s)",
		typeName(f.Type), CredAuthorizedUser, CredServiceAccount, CredImpersonated, CredAuthorizedUser)
}

// knownTypes are Google's credential types, named in refusals; any other
// value of a file's type isn't repeated.
var knownTypes = []string{CredAuthorizedUser, CredServiceAccount, CredImpersonated,
	"external_account", "external_account_authorized_user", "gdch_service_account"}

// typeName names a credential type for a message without repeating a
// value that isn't one of Google's.
func typeName(t string) string {
	if slices.Contains(knownTypes, t) {
		return "type " + t
	}
	return "an unknown type"
}

// ReadCredentialsFile reads and checks the credentials file at path, as
// every open of a remote with one does: a regular file (links followed)
// that neither its group nor others may write, holding credentials of an
// accepted type with Google's endpoints. It returns the file's bytes and
// type. It reads nothing from the network.
func ReadCredentialsFile(path string) ([]byte, string, error) {
	fail := func(problem string) ([]byte, string, error) {
		return nil, "", &CredentialsFileError{Path: path, Problem: problem}
	}
	if !filepath.IsAbs(path) {
		return fail("isn't an absolute path")
	}
	// Non-blocking, so a FIFO with no writer can't hang the open; the
	// regular-file check on the opened descriptor follows.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", &CredentialsFileError{Path: path, Problem: "is missing", Missing: true}
	}
	if err != nil {
		return fail(fmt.Sprintf("can't be read (%v)", unwrapPath(err)))
	}
	defer f.Close()
	// Checked on the opened file, so what is read is what was checked.
	fi, err := f.Stat()
	if err != nil {
		return fail(fmt.Sprintf("can't be read (%v)", unwrapPath(err)))
	}
	if !fi.Mode().IsRegular() {
		return fail("isn't a regular file")
	}
	if perm := fi.Mode().Perm(); perm&0o022 != 0 {
		return fail(fmt.Sprintf("is writable by others (mode %04o): run chmod go-w %s", perm, path))
	}
	data, err := io.ReadAll(io.LimitReader(f, maxCredentialsSize+1))
	if err != nil {
		return fail(fmt.Sprintf("can't be read (%v)", unwrapPath(err)))
	}
	if len(data) > maxCredentialsSize {
		return fail("is too large to be a credentials file")
	}
	var cf credFile
	if err := json.Unmarshal(data, &cf); err != nil {
		return fail("isn't a JSON credentials file")
	}
	if p := cf.check(false); p != "" {
		return fail(p)
	}
	// The loader's own parse, offline, so a file it would refuse at the
	// next open is refused now.
	if _, err := google.CredentialsFromJSONWithTypeAndParams(context.Background(), data, google.CredentialsType(cf.Type), google.CredentialsParams{Scopes: []string{GCSScope}}); err != nil {
		return fail(loadProblem(err))
	}
	if cf.Type == CredServiceAccount {
		if err := checkPrivateKey(cf.PrivateKey); err != nil {
			return fail("has a private_key that isn't an RSA key in PEM, PKCS#8 or PKCS#1 form")
		}
	}
	return data, cf.Type, nil
}

// loadProblem describes the loader's refusal without its values: a
// field of the wrong type is named, anything else isn't repeated.
func loadProblem(err error) string {
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) && te.Field != "" {
		return fmt.Sprintf("has a field %s of the wrong type", te.Field)
	}
	return "can't be loaded as Google credentials"
}

// checkPrivateKey parses a service account's key as the token source
// will: PEM (or raw DER), PKCS#8 or PKCS#1, RSA.
func checkPrivateKey(key string) error {
	der := []byte(key)
	if b, _ := pem.Decode(der); b != nil {
		der = b.Bytes
	}
	if k, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		if _, ok := k.(*rsa.PrivateKey); ok {
			return nil
		}
		return errors.New("not RSA")
	}
	_, err := x509.ParsePKCS1PrivateKey(der)
	return err
}

// unwrapPath drops the path from a file error, which the message names
// already.
func unwrapPath(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// credentialsFromFile loads the credentials in the file at path, checked
// first (ReadCredentialsFile). ctx carries the token requests' client and
// outlives the call.
func credentialsFromFile(ctx context.Context, path string) (*google.Credentials, error) {
	data, typ, err := ReadCredentialsFile(path)
	if err != nil {
		return nil, err
	}
	creds, err := google.CredentialsFromJSONWithTypeAndParams(ctx, data, google.CredentialsType(typ), google.CredentialsParams{Scopes: []string{GCSScope}})
	if err != nil {
		return nil, &CredentialsFileError{Path: path, Problem: loadProblem(err)}
	}
	creds.TokenSource = fileTokenSource{src: creds.TokenSource, path: path}
	return creds, nil
}

// AllowCredentialEndpoints makes tokenURL an accepted token endpoint and
// iamBase the accepted impersonation base, for tests that point
// credentials files at fakes; the returned function restores both. Never
// call it outside tests.
func AllowCredentialEndpoints(tokenURL, iamBase string) (restore func()) {
	oldTok, oldIAM := credTokenURLs, credImpersonationBase
	credTokenURLs = append(slices.Clone(credTokenURLs), tokenURL)
	credImpersonationBase = iamBase
	return func() { credTokenURLs, credImpersonationBase = oldTok, oldIAM }
}

// fileTokenSource is a credentials file's token source. Its errors name
// the file and keep only the endpoint's status and OAuth error code: the
// loaders' own can carry the answer's body.
type fileTokenSource struct {
	src  oauth2.TokenSource
	path string
}

func (s fileTokenSource) Token() (*oauth2.Token, error) {
	t, err := s.src.Token()
	if err != nil {
		return nil, &TokenError{Path: s.path, err: err}
	}
	return t, nil
}

// TokenError is a failed token request for a credentials file. It
// unwraps to the loader's error, but its text holds no answer body.
type TokenError struct {
	Path string
	err  error
}

// oauthErrorCodes are the OAuth 2.0 token endpoint's error codes (RFC
// 6749, 5.2) a refusal repeats.
var oauthErrorCodes = []string{"invalid_request", "invalid_client", "invalid_grant",
	"unauthorized_client", "unsupported_grant_type", "invalid_scope", "access_denied"}

// impersonateStatus is how the impersonation's own answer says its
// status: the first "oauth2/google: " the error holds starts it, so a
// source token's failure quoted after it ("unable to generate access
// token: ...") can't be read for one.
var impersonateStatus = regexp.MustCompile(`^oauth2/google: status code (\d{3}): `)

// impersonationStatus returns the status of the impersonation answer err
// says, or 0.
func impersonationStatus(err error) int {
	text := err.Error()
	i := strings.Index(text, "oauth2/google: ")
	if i < 0 {
		return 0
	}
	m := impersonateStatus.FindStringSubmatch(text[i:])
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

func (e *TokenError) Error() string {
	var why string
	var re *oauth2.RetrieveError
	var ue *url.Error
	switch {
	case errors.As(e.err, &re):
		// Only a standard OAuth error code is repeated: the answer's
		// field could hold anything.
		code := ""
		if slices.Contains(oauthErrorCodes, re.ErrorCode) {
			code = re.ErrorCode
		}
		why = "refused"
		switch {
		case re.Response != nil && code != "":
			why += fmt.Sprintf(" (HTTP %d, %s)", re.Response.StatusCode, code)
		case re.Response != nil:
			why += fmt.Sprintf(" (HTTP %d)", re.Response.StatusCode)
		case code != "":
			why += " (" + code + ")"
		}
	case errors.Is(e.err, context.Canceled), errors.Is(e.err, context.DeadlineExceeded):
		why = e.err.Error()
	case errors.As(e.err, &ue):
		// A transport failure: the URL and the cause, no body.
		why = ue.Error()
	default:
		if n := impersonationStatus(e.err); n != 0 {
			why = fmt.Sprintf("refused (HTTP %d)", n)
		} else {
			why = "failed"
		}
	}
	return fmt.Sprintf("credentials file %s: token request %s", e.Path, why)
}

func (e *TokenError) Unwrap() error { return e.err }

// refusedStatus returns the HTTP status of an impersonation refusal,
// which comes back as a plain error saying it, or 0.
func (e *TokenError) refusedStatus() int {
	var re *oauth2.RetrieveError
	if errors.As(e.err, &re) {
		return 0
	}
	return impersonationStatus(e.err)
}
