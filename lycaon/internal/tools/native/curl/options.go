package curl

import (
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// dataPart is one -d, --data-raw, --data-binary or --data-urlencode value in
// argv order; parts join with '&' as curl does.
type dataPart struct {
	kind string
	inlineOrFile
}

// writeToken is one literal run or variable of a -w format.
type writeToken struct {
	literal  string
	variable string
}

// failMode is -f/--fail or --fail-with-body: an HTTP status of 400 or more
// exits 22, without or with the body.
type failMode uint8

const (
	failNever failMode = iota
	failQuiet
	failWithBody
)

// tlsOptions name the request's added trust and client identity files.
type tlsOptions struct {
	cacert, capath, cert, key *fileOperand
	certPass, pass            string
}

type options struct {
	url        string
	method     string
	headers    [][2]string
	data       []dataPart
	forms      []formPart
	user       string
	output     *fileOperand
	dumpHeader *fileOperand
	cookieJar  *fileOperand
	managedOptions
	cookies []inlineOrFile
	reportOptions
	head           bool
	location       bool
	pathAsIs       bool
	redirectLimit  int
	referer        string
	fail           failMode
	maxTime        time.Duration
	connectTimeout time.Duration
	unixSocket     string
	compressed     bool
	userAgent      string
	get            bool
	json           []inlineOrFile
	upload         *fileOperand
	byteRange      string
	tls            tlsOptions
	dial           []outboundhttp.ResolveMapping
	// files holds every fileOperand above in argv order.
	files []*fileOperand
}

// reportOptions decide what the program prints beside the body it fetched.
type reportOptions struct {
	writeOut    []writeToken
	hasWriteOut bool
	silent      bool
	showError   bool
	include     bool
	verbose     bool
}

// managedOptions are the forms that stock curl does not have. They name secrets
// and redactions that the host holds.
type managedOptions struct {
	managedCookies  string
	managedTokens   string
	reviewRedaction string
	captures        []any
}

func usage(word, expected string) error {
	return projectpaths.RefuseOperand("curl", "curl [OPTIONS] URL", word, expected)
}

// parseOptions reads the bound forms in argv order. Values are data: header
// text, bodies and secret references are carried, never interpreted here.
//
//nolint:funlen // Flat switch over supported curl option flags in argv order.
func parseOptions(bound commandprogram.BoundArgv) (options, error) {
	var o options
	var connectTo []outboundhttp.ResolveMapping
	var remoteName bool
	for _, item := range bound.Items {
		option := item.Option
		if option == nil {
			continue
		}
		var field commandprogram.Field
		if len(option.Values) > 0 {
			field = option.Values[0]
		}
		value := field.Value
		switch option.Key {
		case "-s":
			o.silent = true
		case "-S":
			o.showError = true
		case "-i":
			o.include = true
		case "-I":
			o.head = true
		case "-L":
			o.location = true
		case "--path-as-is":
			o.pathAsIs = true
		case "--max-redirs":
			limit, err := strconv.Atoi(value)
			if err != nil || limit < 1 {
				return options{}, usage(value, "a positive number of redirects; without -L none is followed")
			}
			o.redirectLimit = limit
		case "-e":
			if strings.HasSuffix(value, ";auto") {
				return options{}, usage(value, "the referring URL itself")
			}
			o.referer = value
		case "-O":
			remoteName = true
		case "-f", "--fail-with-body":
			mode := failQuiet
			if option.Key == "--fail-with-body" {
				mode = failWithBody
			}
			if o.fail != failNever && o.fail != mode {
				return options{}, usage(option.Spelling, "either --fail or --fail-with-body, not both")
			}
			o.fail = mode
		case "-v":
			o.verbose = true
		case "--cacert":
			o.setFile(&o.tls.cacert, field, false)
		case "--capath":
			o.setFile(&o.tls.capath, field, false)
		case "-E":
			field.Value, o.tls.certPass = splitCertPassword(value)
			o.setFile(&o.tls.cert, field, false)
		case "--key":
			o.setFile(&o.tls.key, field, false)
		case "--pass":
			o.tls.pass = value
		case "--cert-type":
			if !strings.EqualFold(value, "PEM") {
				return options{}, &toolrejection.ToolReject{Code: policycode.CommandOptionUnsupported, Data: map[string]any{
					"command": "curl", "word": value, "expected": "PEM; convert DER or PKCS#12 material to PEM first", "expected_form": "curl --cert-type PEM"}}
			}
		case "-T":
			o.setFile(&o.upload, field, false)
		case "-r":
			if !validRange(value) {
				return options{}, usage(value, "a byte range such as 0-99, 100- or -500, comma-separated")
			}
			o.byteRange = value
		case "--resolve":
			mapping, err := parseResolve(value)
			if err != nil {
				return options{}, err
			}
			o.dial = append(o.dial, mapping)
		case "--connect-to":
			mapping, err := parseConnectTo(value)
			if err != nil {
				return options{}, err
			}
			connectTo = append(connectTo, mapping)
		case "-k":
			return options{}, &toolrejection.ToolReject{Code: policycode.CommandTlsVerificationRequired, Data: map[string]any{"command": "curl", "option": option.Spelling}}
		case "--compressed":
			o.compressed = true
		case "-A":
			o.userAgent = value
		case "-G":
			o.get = true
		case "--json":
			o.json = append(o.json, o.atFile(field))
		case "-X":
			o.method = value
		case "-H":
			name, rest, ok := strings.Cut(value, ":")
			if !ok {
				name, ok = strings.CutSuffix(value, ";")
				if !ok {
					return options{}, usage(value, "a header as Name: value, or Name; for an empty value")
				}
				rest = ""
			}
			o.headers = append(o.headers, [2]string{strings.TrimSpace(name), strings.TrimSpace(rest)})
		case "-d":
			o.data = append(o.data, dataPart{"data", o.atFile(field)})
		case "--data-raw":
			o.data = append(o.data, dataPart{"raw", inlineOrFile{text: value}})
		case "--data-binary":
			o.data = append(o.data, dataPart{"binary", o.atFile(field)})
		case "--data-urlencode":
			o.data = append(o.data, dataPart{"urlencode", o.urlencodeValue(field)})
		case "-F":
			part, err := o.formValue(field)
			if err != nil {
				return options{}, err
			}
			o.forms = append(o.forms, part)
		case "--form-string":
			name, text, ok := strings.Cut(value, "=")
			if !ok || name == "" {
				return options{}, usage(value, "a form part as name=value")
			}
			o.forms = append(o.forms, formPart{name: name, inlineOrFile: inlineOrFile{text: text}})
		case "-u":
			o.user = value
		case "-o":
			o.setFile(&o.output, field, true)
		case "-D":
			o.setFile(&o.dumpHeader, field, true)
		case "--managed-cookie-jar", "--managed-token-jar":
			if strings.TrimSpace(value) == "" {
				return options{}, usage(option.Spelling, "a managed jar name")
			}
			if option.Key == "--managed-cookie-jar" {
				o.managedCookies = value
			} else {
				o.managedTokens = value
			}
		case "--review-redaction":
			if len(value) == 0 || len(value) > 64 {
				return options{}, usage(option.Spelling, "a redaction receipt")
			}
			o.reviewRedaction = value
		case "--capture-token":
			name, from, ok := strings.Cut(value, "=")
			if !ok || strings.TrimSpace(name) == "" || !(strings.HasPrefix(from, "json:") || strings.HasPrefix(from, "header:")) || strings.TrimSpace(strings.SplitN(from, ":", 2)[1]) == "" || len(o.captures) >= 16 {
				return options{}, usage(option.Spelling, "up to 16 NAME=json:PATH or NAME=header:FIELD captures")
			}
			o.captures = append(o.captures, map[string]any{"name": name, "from": from})
		case "-c":
			o.setFile(&o.cookieJar, field, true)
		case "-b":
			o.cookies = append(o.cookies, o.cookieValue(field))
		case "-w":
			tokens, err := parseWriteOut(value)
			if err != nil {
				return options{}, err
			}
			o.writeOut, o.hasWriteOut = tokens, true
		case "--max-time":
			d, err := seconds(value)
			if err != nil {
				return options{}, err
			}
			o.maxTime = d
		case "--connect-timeout":
			d, err := seconds(value)
			if err != nil {
				return options{}, err
			}
			o.connectTimeout = d
		case "--unix-socket":
			o.unixSocket = value
		}
	}
	operands := bound.Operands()
	if len(operands) != 1 {
		return options{}, usage("curl", "exactly one URL")
	}
	if err := o.setURL(operands[0], remoteName); err != nil {
		return options{}, err
	}
	if len(o.forms) > 0 && (len(o.data) > 0 || len(o.json) > 0) {
		return options{}, usage("-F", "either -F or -d style data, not both")
	}
	if len(o.json) > 0 && len(o.data) > 0 {
		return options{}, usage("--json", "either --json or -d style data, not both")
	}
	if o.get && len(o.forms) > 0 {
		return options{}, usage("-G", "query data from -d forms, not -F parts")
	}
	uploads := o.upload.path() != ""
	if o.head && (len(o.forms) > 0 || len(o.data) > 0 || len(o.json) > 0 || uploads) {
		return options{}, usage("-I", "a HEAD request without a body")
	}
	if uploads && (len(o.forms) > 0 || len(o.data) > 0 || len(o.json) > 0) {
		return options{}, usage("-T", "either -T or -d, -F and --json bodies, not both")
	}
	if uploads && o.get {
		return options{}, usage("-G", "query data from -d forms, not an -T upload")
	}
	if o.managedCookies != "" && (len(o.cookies) > 0 || o.cookieJar.path() != "") {
		return options{}, usage("--managed-cookie-jar", "a single cookie store for the transfer")
	}
	if len(o.captures) != 0 && o.managedTokens == "" {
		return options{}, usage("--capture-token", "--managed-token-jar NAME")
	}
	o.dial = composeDial(connectTo, o.dial)
	return o, nil
}

func seconds(value string) (time.Duration, error) {
	f, err := strconv.ParseFloat(value, 64)
	d, ok := commandprogram.ScaleDuration(f, time.Second)
	if err != nil || !ok {
		return 0, usage(value, "a nonnegative number of seconds")
	}
	return d, nil
}

// writeOutVariables are the catalog's -w variables.
var writeOutVariables = map[string]bool{
	"http_code": true, "size_download": true, "url_effective": true, "time_total": true,
	"time_namelookup": true, "time_connect": true, "time_appconnect": true, "time_starttransfer": true,
	"remote_ip": true, "remote_port": true, "content_type": true, "http_version": true,
	"num_redirects": true, "redirect_url": true, "size_upload": true, "size_header": true,
	"speed_download": true, "exitcode": true,
}

// parseWriteOut accepts %{variable}, %% and the \n, \t, \r and \\ escapes.
func parseWriteOut(format string) ([]writeToken, error) {
	var tokens []writeToken
	var literal strings.Builder
	flush := func() {
		if literal.Len() > 0 {
			tokens = append(tokens, writeToken{literal: literal.String()})
			literal.Reset()
		}
	}
	for i := 0; i < len(format); i++ {
		c := format[i]
		switch {
		case c == '%' && i+1 < len(format) && format[i+1] == '%':
			literal.WriteByte('%')
			i++
		case c == '%' && i+1 < len(format) && format[i+1] == '{':
			end := strings.IndexByte(format[i:], '}')
			if end < 0 {
				return nil, usage(format, "a closed %{variable}")
			}
			name := format[i+2 : i+end]
			if !writeOutVariables[name] {
				return nil, usage("%{"+name+"}", "a supported variable such as %{http_code}, %{time_total}, %{remote_ip} or %{exitcode}")
			}
			flush()
			tokens = append(tokens, writeToken{variable: name})
			i += end
		case c == '\\' && i+1 < len(format):
			switch format[i+1] {
			case 'n':
				literal.WriteByte('\n')
			case 't':
				literal.WriteByte('\t')
			case 'r':
				literal.WriteByte('\r')
			case '\\':
				literal.WriteByte('\\')
			default:
				literal.WriteByte(c)
				continue
			}
			i++
		default:
			literal.WriteByte(c)
		}
	}
	flush()
	return tokens, nil
}
