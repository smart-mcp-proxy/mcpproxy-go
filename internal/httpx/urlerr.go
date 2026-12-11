package httpx

import (
	"errors"
	"net/url"
	"strings"
)

// URLParseReason renders a url.Parse failure without the URL (issue #2222).
//
// url.Parse's *url.Error quotes the whole input, and its inner errors quote
// pieces of it ("invalid port \":<password>\" after host" when a user:password
// URL lost its "@host"). A configured URL may carry a token in its userinfo,
// query or fragment, and these errors reach logs, server health and REST, so
// only the unquoted reason is kept: "invalid port", "invalid URL escape",
// "invalid userinfo".
func URLParseReason(err error) string {
	if err == nil {
		return ""
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		err = ue.Err
	}
	msg := err.Error()
	if i := strings.IndexByte(msg, '"'); i >= 0 {
		msg = msg[:i]
	}
	msg = strings.TrimSpace(strings.TrimPrefix(msg, "net/url: "))
	if msg == "" {
		return "malformed URL"
	}
	return msg
}
