package kingbase

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cocosip/go-kingbase/internal/wire"
)

// copyBufferSize bounds buffered COPY row data before a CopyData message is
// flushed, so a long import does not accumulate rows in memory.
const copyBufferSize = 64 << 10

// copyInCompletionTimeout bounds the wait for the server's terminal state when
// the row context carries no deadline of its own.
const copyInCompletionTimeout = 2 * time.Minute

var (
	errCopyInClosed        = errors.New("kingbase: COPY statement is closed")
	errCopyInProgress      = errors.New("kingbase: another COPY is already in progress on this connection")
	errCopyOutsideTx       = errors.New("kingbase: COPY FROM STDIN is only supported inside a transaction")
	errCopyTypedFormat     = errors.New("kingbase: typed binary COPY was answered with a text COPY response")
	errCopyBinaryFormat    = errors.New("kingbase: row-framed CopyIn does not accept a binary COPY; use CopyInRawBinary and send the payload yourself")
	errCopyOutNotSupported = errors.New("kingbase: unexpected COPY TO response for a COPY FROM statement")
	errCopyNoCompletion    = errors.New("kingbase: COPY response ended without a completion tag")
	// errCopyThroughExec reports a COPY statement sent through Query/Exec,
	// where the driver has no copy stream to hand the server's data to.
	errCopyThroughExec = errors.New("kingbase: COPY statements are not supported through Query/Exec; use CopyIn on a transaction and Exec its rows")
	// errCopyOutThroughExec reports a COPY TO STDOUT statement sent through
	// Exec, where its payload would be discarded.
	errCopyOutThroughExec = errors.New("kingbase: COPY TO STDOUT must be read through Query, not Exec")
	// errCopyOutWithArgs reports a COPY TO STDOUT statement carrying statement
	// arguments; the COPY grammar has no placeholders, so this is a caller bug.
	errCopyOutWithArgs = errors.New("kingbase: COPY TO STDOUT does not accept statement arguments")
	// errCopyOutPrepared reports a prepared COPY TO STDOUT statement: the
	// extended protocol cannot stream its payload back to the caller.
	errCopyOutPrepared = errors.New("kingbase: COPY TO STDOUT cannot be prepared; run it through QueryContext on a connection")
	// errCopyOutWithoutData reports a COPY that completed without sending a
	// payload, such as a server-side COPY to a file the driver does not inspect.
	errCopyOutWithoutData = errors.New("kingbase: COPY completed without returning data; server-side COPY TO a file is not supported")
	// errCopyToFile reports a server-side COPY ... TO a file or program, which
	// returns no payload for the client to read.
	errCopyToFile = errors.New("kingbase: server-side COPY ... TO a file or program is not supported; use COPY ... TO STDOUT and read the chunks through Query")
	// errCopyMultiStatement reports a COPY that shares a simple-query batch with
	// another statement, which the driver cannot stream safely either way.
	errCopyMultiStatement = errors.New("kingbase: COPY cannot be combined with other statements in one query")
	// errCopyInBroken reports a row Exec on a COPY stream that already failed.
	// The connection is retired and part of the import may have reached the
	// server, so it is a definite uncertainty rather than a retry-safe signal.
	errCopyInBroken = errors.New("kingbase: COPY stream already failed; its outcome is unknown")
	// errCopySourceUnsupported reports a COPY the driver cannot stream row by
	// row because the server, not the caller, supplies the input.
	errCopySourceUnsupported = errors.New("kingbase: only COPY ... FROM STDIN can be prepared; a server-side COPY FROM a file or program is not supported")
	// errCopyFailedTx distinguishes a failed transaction from no transaction at
	// all, so the caller learns why the stream cannot start.
	errCopyFailedTx = errors.New("kingbase: COPY FROM STDIN is not possible in a failed transaction; roll back first")
	// errCopyStreamAbandoned is the CopyFail reason for a stream the caller left
	// unfinished before running another command.
	errCopyStreamAbandoned = errors.New("kingbase: COPY stream was abandoned before it completed")
	// errCopyByteValue reports a raw byte slice in a row-framed COPY: without the
	// target column type neither the literal nor the hex spelling is safe.
	errCopyByteValue = errors.New("kingbase: a []byte value cannot be imported by a row-framed COPY; pass text as string, or use CopyInBinary/CopyInRawBinary for byte payloads")
	// errCopyNullMarker reports a value that would be read as the statement's
	// NULL marker, which the server matches against the raw field text.
	errCopyNullMarker = errors.New("kingbase: a COPY value equals the statement's NULL marker and would import as NULL; change the value or the NULL option")
	// errUnexpectedCopyResponse reports a COPY response on a command the driver
	// did not start a copy stream for, so the payload cannot be consumed.
	errUnexpectedCopyResponse = errors.New("kingbase: unexpected COPY response")
)

// CopyIn returns a 'COPY ... FROM STDIN' statement for Tx.Prepare. The table is
// resolved through the session search_path; every identifier is quoted
// separately and no value is ever concatenated into the statement.
//
// Call Exec once per row, then Exec with no values to flush and finish the
// import. A single nil argument is a one-column NULL row, not a finish request.
func CopyIn(table string, columns ...string) string {
	return "COPY " + QuoteIdentifier(table) + copyColumnList(columns) + " FROM STDIN"
}

// CopyInSchema is CopyIn with an explicit schema-qualified target table.
func CopyInSchema(schema, table string, columns ...string) string {
	return "COPY " + QuoteIdentifier(schema) + "." + QuoteIdentifier(table) +
		copyColumnList(columns) + " FROM STDIN"
}

// copyColumnList renders the optional column list; an empty list is omitted
// because '()' is not valid COPY grammar.
func copyColumnList(columns []string) string {
	if len(columns) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(" (")
	for i, column := range columns {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(QuoteIdentifier(column))
	}
	b.WriteByte(')')
	return b.String()
}

// QuoteIdentifier quotes an SQL identifier by doubling embedded double quotes.
// Anything after a NUL byte is dropped, because a NUL cannot be represented on
// the wire and would otherwise fail the whole statement.
func QuoteIdentifier(name string) string {
	if end := strings.IndexByte(name, 0); end >= 0 {
		name = name[:end]
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// isCopyStatement reports whether the first keyword is COPY. Leading whitespace
// is ignored; a statement that hides COPY behind a leading comment is ordinary
// SQL. The keyword must end at a word boundary, so an ordinary statement whose
// first word merely begins with COPY is not captured.
func isCopyStatement(query string) bool {
	query = strings.TrimLeft(query, " \t\r\n")
	if len(query) < 4 || !strings.EqualFold(query[:4], "COPY") {
		return false
	}
	return len(query) == 4 || !isIdentifierByte(query[4])
}

// rejectMultiStatementCopy rejects any batch in which COPY shares the request
// with another statement. The check is lexical, so it fails before bytes reach
// the server and before an earlier statement can execute.
func rejectMultiStatementCopy(query string, profile modeProfile) error {
	statements, err := splitStatementText(query, profile)
	if err != nil {
		return fmt.Errorf("kingbase: %w", err)
	}
	nonEmpty, copies := 0, 0
	for _, statement := range statements {
		tokens, err := tokenizeSQL(statement)
		if err != nil {
			return fmt.Errorf("kingbase: %w", err)
		}
		if len(tokens) == 0 {
			continue
		}
		nonEmpty++
		if tokens[0].kind == sqlTokenWord && strings.EqualFold(tokens[0].text, "copy") {
			copies++
		}
	}
	if copies > 0 && nonEmpty > 1 {
		return errCopyMultiStatement
	}
	return nil
}

// splitStatementText splits on top-level semicolons while respecting the mode's
// quoted literals, identifiers, comments and dollar quotes.
func splitStatementText(query string, profile modeProfile) ([]string, error) {
	var statements []string
	start, depth := 0, 0
	for i := 0; i < len(query); {
		end, ok, err := literalSpan(profile, query, i)
		if err != nil {
			return nil, err
		}
		if ok {
			i = end
			continue
		}
		switch query[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ';':
			if depth == 0 {
				statements = append(statements, query[start:i])
				start = i + 1
			}
		}
		i++
	}
	return append(statements, query[start:]), nil
}

// isCopyOutStatement reports whether the statement streams server data to the
// client (COPY ... TO STDOUT). The direction keyword is matched outside quoted
// text, identifiers, comments and parenthesized subqueries, so a column named
// "to" or a subquery returning 'STDOUT' never changes the answer.
func isCopyOutStatement(query string) bool {
	if !isCopyStatement(query) {
		return false
	}
	tokens := sqlKeywords(query)
	for i := 0; i+1 < len(tokens); i++ {
		if tokens[i] == "to" {
			return tokens[i+1] == "stdout"
		}
	}
	return false
}

// isCopyToFileStatement reports a COPY ... TO <file|program> statement: it
// writes on the server and never sends a payload the client could read.
func isCopyToFileStatement(query string) bool {
	if !isCopyStatement(query) {
		return false
	}
	tokens := sqlKeywords(query)
	for i := 0; i < len(tokens); i++ {
		if tokens[i] == "to" {
			// A destination literal or PROGRAM is not part of the keyword list,
			// so the direction can be the last token.
			return i+1 >= len(tokens) || tokens[i+1] != "stdout"
		}
	}
	return false
}

// copyDirection reports whether the statement copies from STDIN or to STDOUT.
// The direction keyword is matched outside quoted text, identifiers, comments and
// parenthesized subqueries, so only the real COPY direction is seen.
func copyDirection(query string) (fromStdin, toStdout bool) {
	tokens := sqlKeywords(query)
	for i := 0; i+1 < len(tokens); i++ {
		switch tokens[i] {
		case "from":
			return tokens[i+1] == "stdin", false
		case "to":
			return false, tokens[i+1] == "stdout"
		}
	}
	return false, false
}

// sqlKeywords returns the lowercase unquoted keywords of a statement in order.
// String literals, quoted identifiers, comments and dollar-quoted bodies are
// skipped, so only real SQL keywords remain; words nested in parentheses are
// left out because a subquery cannot change the COPY direction.
func sqlKeywords(query string) []string {
	var keywords []string
	depth := 0
	for i := 0; i < len(query); {
		c := query[i]
		switch {
		case c == '-' && i+1 < len(query) && query[i+1] == '-':
			if end := strings.IndexByte(query[i:], '\n'); end >= 0 {
				i += end + 1
			} else {
				i = len(query)
			}
		case c == '/' && i+1 < len(query) && query[i+1] == '*':
			i = skipBlockComment(query, i)
		case c == '\'' || c == '"':
			i = skipQuoted(query, i, false)
		case c == '$':
			if end, ok := dollarQuoteAt(query, i); ok {
				i = end
			} else {
				i++
			}
		case c == '(':
			depth++
			i++
		case c == ')':
			if depth > 0 {
				depth--
			}
			i++
		case isIdentifierStart(c):
			end := identifierEnd(query, i)
			if depth == 0 {
				keywords = append(keywords, strings.ToLower(query[i:end]))
			}
			i = end
		default:
			i++
		}
	}
	return keywords
}

// queryCopyOut runs 'COPY ... TO STDOUT' and returns the server payload as a
// chunk stream. Each Next call yields one protocol chunk; concatenating the
// chunks yields the COPY payload, which is text or binary according to the
// statement.
func (c *conn) queryCopyOut(ctx context.Context, query string) (driver.Rows, error) {
	if err := c.beginCommand(ctx); err != nil {
		return nil, err
	}
	c.commandSent = true
	if err := c.writer.WriteMessage(wire.MsgQuery, wire.EncodeQuery(query)); err != nil {
		c.retire()
		return nil, fmt.Errorf("kingbase: send query: %w", err)
	}
	for {
		typ, payload, err := c.reader.ReadMessage()
		if err != nil {
			c.retire()
			return nil, fmt.Errorf("kingbase: read COPY response: %w", err)
		}
		if handled, err := c.handleAsync(typ, payload); handled {
			if err != nil {
				c.retire()
				return nil, err
			}
			continue
		}
		switch typ {
		case wire.MsgCopyOutResponse:
			response, err := wire.DecodeCopyOutResponse(payload)
			if err != nil {
				c.retire()
				return nil, uncertain(fmt.Errorf("kingbase: malformed CopyOutResponse: %w", err))
			}
			// The stream owns the wire until it is drained, so a command issued
			// while database/sql still holds these rows finishes it first
			// instead of reading its payload as that command's response.
			stream := &copyOutRows{conn: c, format: response.Format}
			c.setActiveRows(stream)
			return stream, nil
		case wire.MsgErrorResponse:
			return nil, commandError(serverError(payload), c.drainToReady())
		case wire.MsgCommandComplete, wire.MsgEmptyQueryResponse:
			// A COPY that wrote to a server-side file sends no payload; report
			// that instead of inventing an empty stream.
			if err := c.drainToReady(); err != nil {
				return nil, err
			}
			return nil, errCopyOutWithoutData
		default:
			c.retire()
			return nil, uncertain(fmt.Errorf("kingbase: unexpected message %q before a COPY stream", typ))
		}
	}
}

// CopyInRaw returns a 'COPY ... FROM STDIN WITH (FORMAT text)' statement for
// Tx.Prepare. Every Exec argument is one payload chunk written unchanged, so
// the caller owns the row framing and the escaping; an explicit FORMAT selects
// this raw mode. A zero-argument Exec still finishes the stream.
func CopyInRaw(table string, columns ...string) string {
	return "COPY " + QuoteIdentifier(table) + copyColumnList(columns) + " FROM STDIN WITH (FORMAT text)"
}

// CopyInRawSchema is CopyInRaw with an explicit schema-qualified target table.
func CopyInRawSchema(schema, table string, columns ...string) string {
	return "COPY " + QuoteIdentifier(schema) + "." + QuoteIdentifier(table) +
		copyColumnList(columns) + " FROM STDIN WITH (FORMAT text)"
}

// CopyInRawBinary is CopyInRaw with the binary wire format. The caller supplies
// the complete payload in the server's encoding, including the header and the
// trailer; the driver never inspects, validates or rewrites those bytes.
func CopyInRawBinary(table string, columns ...string) string {
	return "COPY " + QuoteIdentifier(table) + copyColumnList(columns) + " FROM STDIN WITH (FORMAT binary)"
}

// CopyInRawBinarySchema is CopyInRawBinary with a schema-qualified target table.
func CopyInRawBinarySchema(schema, table string, columns ...string) string {
	return "COPY " + QuoteIdentifier(schema) + "." + QuoteIdentifier(table) +
		copyColumnList(columns) + " FROM STDIN WITH (FORMAT binary)"
}

// copyFormat is the COPY data format named by the statement.
type copyFormat uint8

const (
	copyFormatText copyFormat = iota
	copyFormatCSV
	copyFormatBinary
)

// copyInIsRaw reports whether the statement names an explicit COPY format, which
// makes every Exec argument one raw payload chunk instead of a row. Both FORMAT
// option spellings and the legacy bare CSV/BINARY form are recognised, and a
// format the driver cannot frame as rows is rejected before the statement is
// sent instead of being streamed with row escaping.
func copyInIsRaw(query string) (bool, error) {
	_, explicit, err := copyFormatOption(query)
	return explicit, err
}

// copyFormatOption reads the format named by the statement's options. The value
// may be a bare word (WITH (FORMAT csv)), a single-quoted string (FORMAT 'csv')
// or an E-string (FORMAT E'csv'), and the legacy COPY ... FROM STDIN CSV form
// omits the option name.
//
// Only the clause after the FROM STDIN source is scanned: the source keyword is
// the last word that can end the target clause, so a relation or column list
// that happens to contain the word "stdin" cannot start the option scan. The
// whole statement is walked in order so that scan starts at the real source.
func copyFormatOption(query string) (copyFormat, bool, error) {
	start, ok := copyOptionStart(query)
	if !ok {
		return copyFormatText, false, nil
	}
	clause := copyOptionClause(query, start)
	pendingFormat := false
	for i := 0; i < len(clause); {
		c := clause[i]
		switch {
		case c == '-' && i+1 < len(clause) && clause[i+1] == '-':
			if end := strings.IndexByte(clause[i:], '\n'); end >= 0 {
				i += end + 1
			} else {
				i = len(clause)
			}
		case c == '/' && i+1 < len(clause) && clause[i+1] == '*':
			i = skipBlockComment(clause, i)
		case c == '\'' || c == '"' || (c == 'E' || c == 'e') && i+1 < len(clause) && clause[i+1] == '\'':
			value, end, err := copyOptionValue(clause, i)
			if err != nil {
				return copyFormatText, false, err
			}
			if pendingFormat {
				format, err := parseCopyFormat(value)
				return format, err == nil, err
			}
			i = end
		case c == '$':
			if end, ok := dollarQuoteAt(clause, i); ok {
				i = end
			} else {
				i++
			}
		case isIdentifierStart(c):
			end := identifierEnd(clause, i)
			word := strings.ToLower(clause[i:end])
			i = end
			if pendingFormat {
				format, err := parseCopyFormat(word)
				return format, err == nil, err
			}
			switch word {
			case "format":
				pendingFormat = true
			case "csv":
				return copyFormatCSV, true, nil
			case "binary":
				return copyFormatBinary, true, nil
			case "text":
				return copyFormatText, true, nil
			}
		default:
			i++
		}
	}
	if pendingFormat {
		return copyFormatText, false, errors.New("kingbase: COPY FORMAT option has no value")
	}
	return copyFormatText, false, nil
}

// copyOptionStart returns the index just past the STDIN source keyword, which is
// where the option clause begins. It is the last "stdin" word at parenthesis
// depth zero that follows the COPY direction keyword, so a relation, column or
// option value named "stdin" cannot be mistaken for the source.
func copyOptionStart(query string) (int, bool) {
	var afterDirection bool
	start := 0
	found := false
	walkSQLWords(query, func(word string, end int) {
		switch {
		case word == "from" || word == "to":
			afterDirection = true
		case afterDirection && word == "stdin":
			start = end
			found = true
			afterDirection = false
		}
	})
	return start, found
}

// walkSQLWords calls visit for every unquoted keyword at parenthesis depth zero,
// with the index just past it.
func walkSQLWords(query string, visit func(word string, end int)) {
	depth := 0
	for i := 0; i < len(query); {
		c := query[i]
		switch {
		case c == '-' && i+1 < len(query) && query[i+1] == '-':
			if end := strings.IndexByte(query[i:], '\n'); end >= 0 {
				i += end + 1
			} else {
				i = len(query)
			}
		case c == '/' && i+1 < len(query) && query[i+1] == '*':
			i = skipBlockComment(query, i)
		case c == '\'' || c == '"':
			i = skipQuoted(query, i, false)
		case (c == 'E' || c == 'e') && i+1 < len(query) && query[i+1] == '\'':
			i = skipQuoted(query, i+1, true)
		case c == '$':
			if end, ok := dollarQuoteAt(query, i); ok {
				i = end
			} else {
				i++
			}
		case c == '(':
			depth++
			i++
		case c == ')':
			if depth > 0 {
				depth--
			}
			i++
		case isIdentifierStart(c):
			end := identifierEnd(query, i)
			if depth == 0 {
				visit(strings.ToLower(query[i:end]), end)
			}
			i = end
		default:
			i++
		}
	}
}

// parseCopyFormat maps a COPY format name to its kind.
func parseCopyFormat(value string) (copyFormat, error) {
	switch strings.ToLower(value) {
	case "text":
		return copyFormatText, nil
	case "csv":
		return copyFormatCSV, nil
	case "binary":
		return copyFormatBinary, nil
	default:
		return copyFormatText, fmt.Errorf("kingbase: unsupported COPY format %s", boundedValue(value))
	}
}

// copyTextFraming is the row framing a text COPY statement declares. The driver
// frames rows itself, so it must use the statement's own DELIMITER, NULL marker
// and HEADER setting: writing its defaults into a stream the server parses with
// other options would import a NULL as the marker text, drop the first row as a
// header, or collapse two columns into one.
type copyTextFraming struct {
	delimiter byte
	null      string
	header    bool
}

// defaultCopyFraming is what a COPY statement without options implies.
var defaultCopyFraming = copyTextFraming{delimiter: '\t', null: `\N`}

// copyTextFramingOption reads the framing options of a text COPY statement. Only
// the option clause after the source is scanned. A statement whose options the
// driver cannot reproduce in row framing fails before the statement is sent, so
// a hand-written COPY never imports mis-framed data.
func copyTextFramingOption(query string) (copyTextFraming, error) {
	framing := defaultCopyFraming
	start, ok := copyOptionStart(query)
	if !ok {
		return framing, nil
	}
	var err error
	walkCopyOptions(copyOptionClause(query, start), func(option, value string) bool {
		if option == "" {
			return true
		}
		if applyErr := framing.apply(option, value); applyErr != nil {
			err = applyErr
			return false
		}
		return true
	})
	if err != nil {
		return framing, err
	}
	if err := framing.validate(); err != nil {
		return framing, err
	}
	return framing, err
}

// copyOptionClause returns the option text after STDIN, stopping before a
// top-level WHERE predicate so predicate words cannot be read as COPY options.
func copyOptionClause(query string, start int) string {
	if start >= len(query) {
		return ""
	}
	clause := query[start:]
	end := len(clause)
	walkSQLWords(clause, func(word string, wordEnd int) {
		if word == "where" && end == len(clause) {
			end = wordEnd - len(word)
		}
	})
	return clause[:end]
}

// walkCopyOptions calls visit for each `NAME value` pair in an option clause.
// The clause is either the legacy bare list (COPY ... FROM STDIN CSV) or a
// parenthesized option list, whose parentheses are not option names. Both option
// spellings are accepted, a bare word and a quoted string, and an
// option whose value is irrelevant to framing is still reported so the caller
// can ignore it by name. visit returns false to stop the walk.
func walkCopyOptions(clause string, visit func(option, value string) bool) {
	option := ""
	depth := 0
	// flush ends a pending option whose value was omitted: the legacy syntax
	// spells a true option as a bare word and `WITH (HEADER)` has no value at
	// all, and the server reads both as true.
	flush := func() bool {
		if option == "" {
			return true
		}
		value := option
		option = ""
		return visit(value, "true")
	}
	for i := 0; i < len(clause); {
		c := clause[i]
		if end, ok := copyCommentSpan(clause, i); ok {
			i = end
			continue
		}
		switch {
		case c == '\'' || c == '"' || ((c == 'E' || c == 'e') && i+1 < len(clause) && clause[i+1] == '\''):
			value, end, err := copyOptionValue(clause, i)
			if err != nil || option == "" {
				return
			}
			if !visit(option, value) {
				return
			}
			option = ""
			i = end
		case c == '$':
			if end, ok := dollarQuoteAt(clause, i); ok {
				i = end
			} else {
				i++
			}
		case c == '(' || c == ')' || (c == ',' && depth > 0):
			if c != '(' && !flush() {
				return
			}
			depth = copyClauseSeparator(c, depth)
			option = ""
			i++
		case isIdentifierStart(c):
			next, ok := walkCopyOptionWord(clause, i, &option, visit)
			if !ok {
				return
			}
			i = next
		default:
			if option != "" && c >= '0' && c <= '9' {
				value, end := copyOptionNumber(clause, i)
				if !visit(option, value) {
					return
				}
				option = ""
				i = end
				continue
			}
			i++
		}
	}
	flush()
}

// walkCopyOptionWord consumes one identifier token of an option clause and
// returns the next index. A keyword that opens the list is dropped, a keyword
// that names an option after a valueless option completes that option as true
// (the legacy `HEADER DELIMITER '|'` form), and any other word is the pending
// option's value.
func walkCopyOptionWord(clause string, i int, option *string, visit func(option, value string) bool) (int, bool) {
	end := identifierEnd(clause, i)
	word := strings.ToLower(clause[i:end])
	if *option == "" {
		if !copyOptionIntroducer(word) {
			*option = word
		}
		return end, true
	}
	if copyOptionName(word) {
		if !visit(*option, "true") {
			return end, false
		}
		*option = word
		return end, true
	}
	if !visit(*option, word) {
		return end, false
	}
	*option = ""
	return end, true
}

// copyOptionNumber reads a decimal option value, so `HEADER 1` is not skipped.
func copyOptionNumber(clause string, i int) (string, int) {
	end := i
	for end < len(clause) && clause[end] >= '0' && clause[end] <= '9' {
		end++
	}
	return clause[i:end], end
}

// copyOptionName reports whether word introduces an option, so a valueless
// option in front of it is complete.
func copyOptionName(word string) bool {
	switch word {
	case "delimiter", "null", "header", "format", "encoding", "on_error", "freeze":
		return true
	}
	return false
}

// copyCommentSpan returns the end of a comment starting at i, if one does.
// A line comment runs to the end of the clause, which ends the walk.
func copyCommentSpan(clause string, i int) (int, bool) {
	switch {
	case clause[i] == '-' && i+1 < len(clause) && clause[i+1] == '-':
		if end := strings.IndexByte(clause[i:], '\n'); end >= 0 {
			return i + end + 1, true
		}
		return len(clause), true
	case clause[i] == '/' && i+1 < len(clause) && clause[i+1] == '*':
		return skipBlockComment(clause, i), true
	}
	return 0, false
}

// copyClauseSeparator updates the parenthesis depth and resets the pending option
// name at a comma that separates parenthesized options.
func copyClauseSeparator(c byte, depth int) int {
	switch c {
	case '(':
		return depth + 1
	case ')':
		if depth > 0 {
			return depth - 1
		}
	}
	return depth
}

// copyOptionIntroducer reports a keyword that opens the option list rather than
// naming an option.
func copyOptionIntroducer(word string) bool {
	return word == "with" || word == "ok"
}

// copyOptionValue reads the string value at i and returns it with the index just
// past it. An E-string is unescaped; a quoted identifier keeps its doubled
// quotes collapsed.
func copyOptionValue(clause string, i int) (string, int, error) {
	open := i
	backslashEscapes := false
	if clause[i] == 'E' || clause[i] == 'e' {
		open = i + 1
		backslashEscapes = true
	}
	end, _, err := skipQuotedChecked(clause, open, backslashEscapes, "COPY option value")
	if err != nil {
		return "", end, err
	}
	value := clause[open+1 : max(open+1, end-1)]
	if backslashEscapes {
		unescaped, err := unescapeCopyOption(value)
		if err != nil {
			return "", end, err
		}
		value = unescaped
	}
	if clause[i] == '"' {
		value = strings.ReplaceAll(value, `""`, `"`)
	} else {
		// A SQL string literal quotes an embedded quote by doubling it, in
		// both the standard and the E'' spelling.
		value = strings.ReplaceAll(value, "''", "'")
	}
	return value, end, nil
}

// validate rejects a NULL marker the driver could not write literally into the
// statement's framing: an empty marker, a line break or the delimiter itself
// would change where the server ends a field or row.
func (f copyTextFraming) validate() error {
	if f.null == "" {
		return errors.New("kingbase: COPY NULL option has an empty value")
	}
	if strings.ContainsAny(f.null, "\n\r") {
		return fmt.Errorf("kingbase: COPY NULL marker %s cannot contain a line break", boundedValue(f.null))
	}
	if strings.IndexByte(f.null, f.delimiter) >= 0 {
		return fmt.Errorf("kingbase: COPY NULL marker %s cannot contain the delimiter", boundedValue(f.null))
	}
	return nil
}

// apply records one framing option value.
func (f *copyTextFraming) apply(option, value string) error {
	switch option {
	case "delimiter":
		if len(value) != 1 {
			return fmt.Errorf("kingbase: COPY DELIMITER %s is not a single character", boundedValue(value))
		}
		switch value[0] {
		case '\n', '\r':
			return fmt.Errorf("kingbase: COPY DELIMITER %s cannot be a line break", boundedValue(value))
		case '\\':
			// Every escape starts with a backslash, so the driver could not
			// represent a value that contains one under this delimiter.
			return fmt.Errorf("kingbase: COPY DELIMITER %s cannot be a backslash", boundedValue(value))
		}
		f.delimiter = value[0]
	case "null":
		if value == "" {
			return errors.New("kingbase: COPY NULL option has an empty value")
		}
		f.null = value
	case "header":
		switch strings.ToLower(value) {
		case textTrue, "on", "1":
			f.header = true
		case textFalse, "off", "0":
			f.header = false
		default:
			// match/boolean forms the driver cannot reproduce as a header row.
			return fmt.Errorf("kingbase: COPY HEADER %s is not supported for a row-framed import", boundedValue(value))
		}
	case "format":
		// format is handled by copyFormatOption; the value is only a keyword.
	case "encoding":
		if !isUTF8(value) {
			// The driver always writes UTF-8, so a different stream encoding
			// would make the server read the bytes under other rules.
			return fmt.Errorf("kingbase: COPY ENCODING %s is not supported (only UTF8)", boundedValue(value))
		}
	case "on_error", "freeze":
		// Accepted by the server and irrelevant to where a field ends.
	}
	return nil
}

// unescapeCopyOption expands the backslash escapes of an E-string option value.
func unescapeCopyOption(value string) (string, error) {
	if strings.IndexByte(value, '\\') < 0 {
		return value, nil
	}
	var out strings.Builder
	out.Grow(len(value))
	for i := 0; i < len(value); i++ {
		if value[i] != '\\' {
			out.WriteByte(value[i])
			continue
		}
		if i+1 >= len(value) {
			return "", errors.New("kingbase: trailing backslash in a COPY option value")
		}
		i++
		switch value[i] {
		case 'n':
			out.WriteByte('\n')
		case 'r':
			out.WriteByte('\r')
		case 't':
			out.WriteByte('\t')
		case 'b':
			out.WriteByte('\b')
		case 'f':
			out.WriteByte('\f')
		case 'v':
			out.WriteByte('\v')
		case '0', '1', '2', '3', '4', '5', '6', '7':
			number := int(value[i] - '0')
			for digits := 1; digits < 3 && i+1 < len(value) && isOctalByte(value[i+1]); digits++ {
				i++
				number = number*8 + int(value[i]-'0')
			}
			out.WriteByte(byte(number))
		case 'x':
			number, digits := 0, 0
			for digits < 2 && i+1 < len(value) {
				digit, ok := copyHexValue(value[i+1])
				if !ok {
					break
				}
				i++
				number = number*16 + int(digit)
				digits++
			}
			if digits == 0 {
				return "", errors.New("invalid hexadecimal escape in a COPY option value")
			}
			out.WriteByte(byte(number))
		case 'u', 'U':
			width := 4
			if value[i] == 'U' {
				width = 8
			}
			var runeValue rune
			for digits := 0; digits < width; digits++ {
				if i+1 >= len(value) {
					return "", errors.New("short unicode escape in a COPY option value")
				}
				digit, ok := copyHexValue(value[i+1])
				if !ok {
					return "", errors.New("invalid unicode escape in a COPY option value")
				}
				i++
				runeValue = runeValue*16 + rune(digit)
			}
			if !utf8.ValidRune(runeValue) {
				return "", errors.New("invalid unicode code point in a COPY option value")
			}
			out.WriteRune(runeValue)
		default:
			out.WriteByte(value[i])
		}
	}
	return out.String(), nil
}

func copyHexValue(char byte) (byte, bool) {
	switch {
	case char >= '0' && char <= '9':
		return char - '0', true
	case char >= 'a' && char <= 'f':
		return char - 'a' + 10, true
	case char >= 'A' && char <= 'F':
		return char - 'A' + 10, true
	}
	return 0, false
}

// copyOutRows streams the payload of one COPY TO STDOUT response. Chunk
// boundaries follow protocol messages, not rows or lines, so callers must treat
// the concatenation as the authoritative payload.
type copyOutRows struct {
	conn   *conn
	format int8
	ready  bool
	closed bool
}

var _ driver.Rows = (*copyOutRows)(nil)

// Columns reports the single chunk column of the COPY stream.
func (r *copyOutRows) Columns() []string { return []string{"copy"} }

// Next returns the next protocol chunk as []byte. The slice is owned by the
// caller and stays valid after the call.
func (r *copyOutRows) Next(dest []driver.Value) error {
	if len(dest) != 1 {
		return fmt.Errorf("kingbase: COPY stream has 1 column, caller provided %d values", len(dest))
	}
	for {
		if r.ready {
			return io.EOF
		}
		typ, payload, err := r.conn.reader.ReadMessage()
		if err != nil {
			r.fail()
			return uncertain(fmt.Errorf("kingbase: read COPY data: %w", err))
		}
		if handled, err := r.conn.handleAsync(typ, payload); handled {
			if err != nil {
				r.fail()
				return uncertain(err)
			}
			continue
		}
		switch typ {
		case wire.MsgCopyData:
			dest[0] = payload
			return nil
		case wire.MsgCopyDone, wire.MsgCommandComplete:
			continue
		case wire.MsgReadyForQuery:
			r.ready = true
			if err := r.conn.setTxStatus(payload); err != nil {
				r.fail()
				return uncertain(err)
			}
			r.conn.endCommand()
			return io.EOF
		case wire.MsgErrorResponse:
			serverErr := serverError(payload)
			drainErr := r.conn.drainToReady()
			r.ready = drainErr == nil
			if drainErr != nil {
				r.fail()
			}
			return commandError(serverErr, drainErr)
		default:
			r.fail()
			return uncertain(fmt.Errorf("kingbase: unexpected message %q during COPY OUT", typ))
		}
	}
}

// Close drains the rest of the COPY payload and the terminal ReadyForQuery, so
// an abandoned stream still leaves a reusable connection.
func (r *copyOutRows) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	r.conn.clearActiveRows(r)
	if r.ready {
		return nil
	}
	var firstErr error
	for {
		typ, payload, err := r.conn.reader.ReadMessage()
		if err != nil {
			r.fail()
			return uncertain(fmt.Errorf("kingbase: drain COPY stream: %w", err))
		}
		if handled, err := r.conn.handleAsync(typ, payload); handled {
			if err != nil {
				r.fail()
				return uncertain(err)
			}
			continue
		}
		switch typ {
		case wire.MsgCopyData, wire.MsgCopyDone, wire.MsgCommandComplete, wire.MsgEmptyQueryResponse:
			continue
		case wire.MsgErrorResponse:
			if firstErr == nil {
				firstErr = serverError(payload)
			}
		case wire.MsgReadyForQuery:
			r.ready = true
			if err := r.conn.setTxStatus(payload); err != nil {
				r.fail()
				return uncertain(err)
			}
			r.conn.endCommand()
			return firstErr
		default:
			r.fail()
			return uncertain(fmt.Errorf("kingbase: unexpected message %q while draining COPY OUT", typ))
		}
	}
}

// fail retires the connection after a protocol or I/O failure.
func (r *copyOutRows) fail() {
	r.closed = true
	r.conn.clearActiveRows(r)
	r.conn.retire()
}

// prepareCopyIn starts a COPY FROM STDIN stream on a transaction-pinned
// connection. The COPY statement is sent immediately; the returned statement
// accepts rows until Exec is called without values or Close.
func (c *conn) prepareCopyIn(ctx context.Context, query string) (driver.Stmt, error) {
	if isCopyToFileStatement(query) {
		return nil, errCopyToFile
	}
	fromStdin, toStdout := copyDirection(query)
	if toStdout {
		return nil, errCopyOutPrepared
	}
	if !fromStdin {
		// A server-side COPY FROM a file or program completes while the driver
		// waits for a copy stream that never starts, so it is refused before the
		// statement reaches the server.
		return nil, errCopySourceUnsupported
	}
	if c.inNotice.Load() > 0 {
		return nil, errNoticeReentry
	}
	if c.txStatus != wire.StatusInTransaction {
		if c.txStatus == wire.StatusFailedTransaction {
			return nil, errCopyFailedTx
		}
		return nil, errCopyOutsideTx
	}
	if c.currentCopy() != nil {
		return nil, errCopyInProgress
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A malformed typed-binary statement fails before anything is sent.
	types, typed, err := c.copyBinaryKinds(ctx, query)
	if err != nil {
		return nil, err
	}
	raw, err := copyInIsRaw(query)
	if err != nil {
		return nil, err
	}
	raw = raw && !typed
	// A text COPY framed by the driver must reproduce the statement's own field
	// separator, NULL marker and header setting; an option it cannot repeat
	// fails here instead of importing mis-framed data.
	framing := defaultCopyFraming
	if !raw && !typed {
		framing, err = copyTextFramingOption(query)
		if err != nil {
			return nil, err
		}
	}
	// The statement is an ordinary command until the server starts the copy
	// stream: it owns the wire, and the caller's deadline and cancellation bound
	// the handshake instead of being cleared.
	if err := c.beginCommand(ctx); err != nil {
		return nil, err
	}
	c.commandSent = true
	if err := c.writer.WriteMessage(wire.MsgQuery, wire.EncodeQuery(query)); err != nil {
		c.retire()
		return nil, uncertain(fmt.Errorf("kingbase: send COPY: %w", err))
	}
	format, err := c.awaitCopyInResponse(raw || typed)
	// Row contexts bound the stream that follows, so the prepare exchange ends
	// here.
	c.endCommand()
	if err != nil {
		return nil, err
	}
	if c.netConn == nil {
		// The caller's context was cancelled as the server entered copy mode:
		// the statement reached the server but the stream never started.
		return nil, uncertain(errors.New("kingbase: canceled while starting COPY"))
	}
	if typed && format != 1 {
		c.retire()
		return nil, errCopyTypedFormat
	}
	ci := &copyIn{
		conn:     c,
		buffer:   make([]byte, 0, copyBufferSize),
		done:     make(chan struct{}),
		affected: -1,
		raw:      raw,
		typed:    typed,
		kinds:    types,
		framing:  framing,
	}
	c.setActiveCopy(ci)
	go ci.readResult()
	return ci, nil
}

// awaitCopyInResponse consumes the response up to CopyInResponse. A server
// error is a definite outcome and keeps the connection usable; anything the
// driver does not stream (COPY TO, binary COPY, protocol garbage) retires the
// connection instead of leaving a half-consumed copy stream behind.
func (c *conn) awaitCopyInResponse(raw bool) (int8, error) {
	for {
		typ, payload, err := c.reader.ReadMessage()
		if err != nil {
			c.retire()
			return 0, uncertain(fmt.Errorf("kingbase: read COPY response: %w", err))
		}
		if handled, err := c.handleAsync(typ, payload); handled {
			if err != nil {
				c.retire()
				return 0, uncertain(err)
			}
			continue
		}
		switch typ {
		case wire.MsgCopyInResponse:
			response, err := wire.DecodeCopyInResponse(payload)
			if err != nil {
				c.retire()
				return 0, uncertain(fmt.Errorf("kingbase: malformed CopyInResponse: %w", err))
			}
			if response.Format != 0 && !raw {
				c.retire()
				return 0, errCopyBinaryFormat
			}
			return response.Format, nil
		case wire.MsgCopyOutResponse:
			c.retire()
			return 0, errCopyOutNotSupported
		case wire.MsgErrorResponse:
			return 0, c.classifyCommandError(commandError(serverError(payload), c.drainToReady()))
		default:
			c.retire()
			return 0, uncertain(fmt.Errorf("kingbase: unexpected message %q before COPY data", typ))
		}
	}
}

// copyBinaryKinds resolves a typed binary statement's target columns to their
// storage types through the qualified catalog query, so a mode-specific mapping
// is honoured instead of guessed.
func (c *conn) copyBinaryKinds(ctx context.Context, query string) ([]copyKind, bool, error) {
	relation, columns, marked, err := copyBinaryStatement(query)
	if err != nil {
		return nil, marked, err
	}
	if !marked {
		return nil, false, nil
	}
	kinds, unsupported, err := c.copyBinaryColumnKinds(ctx, relation)
	if err != nil {
		return nil, true, err
	}
	resolved := make([]copyKind, 0, len(columns))
	for _, column := range columns {
		kind, ok := kinds[column]
		if !ok {
			if typname, known := unsupported[column]; known {
				return nil, true, fmt.Errorf("kingbase: binary COPY column %q stores %s, which has no binary encoder", column, typname)
			}
			return nil, true, fmt.Errorf("kingbase: binary COPY column %q is not in relation %s", column, relation)
		}
		resolved = append(resolved, kind)
	}
	return resolved, true, nil
}

// copyBinaryColumnKinds reads the relation's storage types. A type without an
// encoder is reported by name instead of failing silently.
func (c *conn) copyBinaryColumnKinds(ctx context.Context, relation string) (map[string]copyKind, map[string]string, error) {
	rows, err := c.querySimple(ctx, copyBinaryColumnQuery(relation))
	if err != nil {
		return nil, nil, fmt.Errorf("kingbase: resolve binary COPY columns: %w", err)
	}
	kinds := make(map[string]copyKind)
	unsupported := make(map[string]string)
	values := make([]driver.Value, 4)
	for {
		err := rows.Next(values)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = rows.Close()
			return nil, nil, fmt.Errorf("kingbase: read binary COPY columns: %w", err)
		}
		name := catalogString(values[0])
		typname := catalogString(values[1])
		typlen, err := catalogInt(values[2])
		if err != nil {
			_ = rows.Close()
			return nil, nil, fmt.Errorf("kingbase: invalid length for binary COPY column %q: %v", name, err)
		}
		schema := catalogString(values[3])
		if kind, ok := copyKindForType(c.mode, schema, typname, typlen); ok {
			kinds[name] = kind
			continue
		}
		unsupported[name] = typname
	}
	if err := rows.Close(); err != nil {
		return nil, nil, fmt.Errorf("kingbase: close binary COPY column query: %w", err)
	}
	return kinds, unsupported, nil
}

// copyIn is one COPY FROM STDIN stream. The completion read runs on its own
// goroutine and only records state; applying that state to the connection
// (transaction status, deadlines, retirement) happens on the owning goroutine so
// connection fields are never mutated concurrently.
type copyIn struct {
	conn   *conn
	buffer []byte
	done   chan struct{}
	raw    bool
	typed  bool
	kinds  []copyKind
	header bool
	// framing is the field separator, NULL marker and header policy the text
	// row path must use, taken from the statement's own COPY options.
	framing copyTextFraming
	// rowStarted records that the first row (or its header line) was written.
	rowStarted bool

	mu       sync.Mutex
	err      error
	bad      bool
	affected int64
	status   byte
	applied  bool
	stop     func() bool
	deadline bool
	closed   bool
}

var (
	_ driver.Stmt            = (*copyIn)(nil)
	_ driver.StmtExecContext = (*copyIn)(nil)
)

// NumInput reports that COPY takes no bound parameters.
func (ci *copyIn) NumInput() int {
	return -1
}

// Exec appends one row without a context.
func (ci *copyIn) Exec(args []driver.Value) (driver.Result, error) {
	return ci.ExecContext(context.Background(), legacyNamedValues(args))
}

// Query rejects a COPY statement that is used as a query source.
func (ci *copyIn) Query([]driver.Value) (driver.Rows, error) {
	return nil, errors.New("kingbase: a COPY statement cannot be queried")
}

// ExecContext appends one row as COPY text. No values flush and finish the
// import. An unencodable value aborts the COPY with CopyFail so the server
// imports nothing from this stream.
func (ci *copyIn) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	// A notice handler runs on whichever goroutine reads the wire; a command
	// from it would wait for a completion this same goroutine must close.
	if ci.conn.inNotice.Load() > 0 {
		return nil, errNoticeReentry
	}
	if ci.closed {
		return nil, errCopyInClosed
	}
	if ci.badConn() {
		// The COPY statement (and possibly earlier rows) already reached the
		// server, so a retry could duplicate data; report the uncertainty
		// instead of the retry-safe driver.ErrBadConn.
		if ci.done != nil {
			if err := ci.complete(); err != nil {
				return nil, err
			}
		} else if err := ci.resultError(); err != nil {
			return nil, err
		}
		return nil, uncertain(errCopyInBroken)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ci.doneClosed() {
		// The server already ended the stream; never write CopyData afterwards.
		if err := ci.complete(); err != nil {
			return nil, err
		}
		return nil, errCopyInClosed
	}
	if err := ci.checkResult(); err != nil {
		return nil, err
	}
	ci.arm(ctx)
	if len(args) == 0 {
		return ci.finish()
	}
	if ci.typed {
		return ci.execTyped(args)
	}
	if ci.raw {
		return ci.execRaw(args)
	}
	// HEADER writes a header line before the first row, as the statement asked:
	// the server would otherwise consume the first data row as the header.
	if ci.framing.header && !ci.rowStarted {
		ci.rowStarted = true
		ci.buffer = append(ci.buffer, '\n')
	}
	for i, arg := range args {
		if arg.Name != "" {
			err := errors.New("kingbase: named parameters are not supported by COPY")
			ci.abort(err)
			_ = ci.complete()
			return nil, err
		}
		if i > 0 {
			ci.buffer = append(ci.buffer, ci.framing.delimiter)
		}
		encoded, err := appendCopyValue(ci.buffer, ci.framing.null, ci.framing.delimiter, arg.Value)
		if err != nil {
			ci.abort(err)
			_ = ci.complete()
			return nil, err
		}
		ci.buffer = encoded
	}
	ci.buffer = append(ci.buffer, '\n')
	if len(ci.buffer) > wire.MaxMessageSize {
		err := errors.New("kingbase: COPY row exceeds the maximum message size")
		ci.abort(err)
		_ = ci.complete()
		return nil, err
	}
	if len(ci.buffer) >= copyBufferSize {
		if err := ci.flush(); err != nil {
			return nil, ci.complete()
		}
	}
	ci.disarm()
	return driver.RowsAffected(0), nil
}

// execRaw writes one caller-supplied payload chunk without adding row framing.
// A binary payload is opaque: the driver forwards it exactly as given.
func (ci *copyIn) execRaw(args []driver.NamedValue) (driver.Result, error) {
	if len(args) != 1 {
		err := fmt.Errorf("kingbase: raw COPY takes one payload argument, got %d", len(args))
		ci.abort(err)
		_ = ci.complete()
		return nil, err
	}
	if args[0].Name != "" {
		err := errors.New("kingbase: named parameters are not supported by COPY")
		ci.abort(err)
		_ = ci.complete()
		return nil, err
	}
	var chunk []byte
	switch value := args[0].Value.(type) {
	case []byte:
		chunk = value
	case string:
		chunk = []byte(value)
	default:
		err := fmt.Errorf("kingbase: raw COPY payload must be []byte or string, got %T", args[0].Value)
		ci.abort(err)
		_ = ci.complete()
		return nil, err
	}
	if len(chunk) > wire.MaxMessageSize {
		err := errors.New("kingbase: COPY chunk exceeds the maximum message size")
		ci.abort(err)
		_ = ci.complete()
		return nil, err
	}
	ci.buffer = append(ci.buffer, chunk...)
	if err := ci.flush(); err != nil {
		return nil, ci.complete()
	}
	ci.disarm()
	return driver.RowsAffected(0), nil
}

// execTyped writes one binary row for a statement built by CopyInBinary: the
// file header once, then the row. A value that does not match its declared type
// aborts the stream, so a partial row is never imported.
func (ci *copyIn) execTyped(args []driver.NamedValue) (driver.Result, error) {
	for _, arg := range args {
		if arg.Name != "" {
			err := errors.New("kingbase: named parameters are not supported by COPY")
			ci.abort(err)
			_ = ci.complete()
			return nil, err
		}
	}
	if !ci.header {
		ci.buffer = append(ci.buffer, copyBinaryHeader...)
		ci.header = true
	}
	next, err := appendCopyBinaryRow(ci.buffer, ci.kinds, args, ci.conn.sessionLocation())
	if err != nil {
		ci.abort(err)
		_ = ci.complete()
		return nil, err
	}
	ci.buffer = next
	if len(ci.buffer) > wire.MaxMessageSize {
		err := errors.New("kingbase: COPY row exceeds the maximum message size")
		ci.abort(err)
		_ = ci.complete()
		return nil, err
	}
	if len(ci.buffer) >= copyBufferSize {
		if err := ci.flush(); err != nil {
			return nil, ci.complete()
		}
	}
	ci.disarm()
	return driver.RowsAffected(0), nil
}

// Close flushes buffered rows and completes the import. Import failures are
// reported here because a statement close is the last chance to surface them.
func (ci *copyIn) Close() error {
	if ci.conn.inNotice.Load() > 0 {
		return errNoticeReentry
	}
	if ci.closed {
		return nil
	}
	ci.closed = true
	if ci.badConn() {
		return ci.complete()
	}
	if err := ci.resultError(); err != nil {
		return ci.complete()
	}
	_, err := ci.finish()
	return err
}

// shutdown aborts an open stream so the connection can run the next command
// (for example a rollback). It waits for the server's terminal state.
func (ci *copyIn) shutdown() {
	if !ci.doneClosed() {
		ci.abort(errCopyStreamAbandoned)
	}
	ci.boundCompletion()
	_ = ci.complete()
}

// finish flushes, sends CopyDone and waits for the server's terminal state.
func (ci *copyIn) finish() (driver.Result, error) {
	if ci.doneClosed() {
		// The server already ended the stream (it hit an error or decided the
		// COPY was complete). Writing buffered CopyData or another CopyDone
		// would be a protocol violation, so report its result instead.
		return driver.RowsAffected(ci.rowsAffected()), ci.complete()
	}
	ci.closed = true
	if ci.typed {
		if !ci.header {
			ci.buffer = append(ci.buffer, copyBinaryHeader...)
			ci.header = true
		}
		ci.buffer = appendCopyBinaryTrailer(ci.buffer)
	}
	if err := ci.flush(); err != nil {
		return nil, ci.complete()
	}
	if err := ci.conn.writer.WriteMessage(wire.MsgCopyDone, nil); err != nil {
		ci.setErr(uncertain(fmt.Errorf("kingbase: complete COPY: %w", err)))
		ci.markBad()
	}
	ci.boundCompletion()
	if err := ci.complete(); err != nil {
		return nil, err
	}
	return driver.RowsAffected(ci.rowsAffected()), nil
}

// abort tells the server to reject the whole COPY stream, so a partly encoded
// row never becomes a partly imported table.
func (ci *copyIn) abort(cause error) {
	ci.setErr(cause)
	if err := ci.conn.writer.WriteMessage(wire.MsgCopyFail, wire.EncodeCopyFail(cause.Error())); err != nil {
		ci.markBad()
	}
}

// flush sends the buffered CopyData message, if any.
func (ci *copyIn) flush() error {
	if len(ci.buffer) == 0 {
		return nil
	}
	err := ci.conn.writer.WriteMessage(wire.MsgCopyData, wire.EncodeCopyData(ci.buffer))
	if err == nil {
		ci.buffer = ci.buffer[:0]
		return nil
	}
	ci.setErr(uncertain(fmt.Errorf("kingbase: write COPY data: %w", err)))
	ci.markBad()
	return ci.resultError()
}

// complete waits for the completion read, then applies its result on the owning
// goroutine. It is idempotent, so Exec, Close and a following command can all
// observe the same terminal state.
func (ci *copyIn) complete() error {
	// A caller that left the stream unfinished (an abort, a close, a following
	// command) must not wait forever for a peer that never answers.
	ci.boundCompletion()
	<-ci.done
	ci.disarm()
	ci.conn.clearActiveCopy(ci)

	ci.mu.Lock()
	status := ci.status
	bad := ci.bad
	err := ci.err
	apply := !ci.applied
	ci.applied = true
	ci.mu.Unlock()

	if !apply {
		return err
	}
	if status != 0 {
		if statusErr := ci.conn.setTxStatus([]byte{status}); statusErr != nil {
			ci.conn.retire()
			if err == nil {
				err = uncertain(statusErr)
			}
		} else {
			ci.conn.endCommand()
		}
	}
	if bad {
		ci.conn.retire()
	}
	return err
}

// checkResult waits for the copy to finish when an error was already observed,
// so callers never run a new command while the copy stream is still being read.
func (ci *copyIn) checkResult() error {
	if ci.resultError() == nil {
		return nil
	}
	return ci.complete()
}

// readResult consumes the completion of the copy stream through ReadyForQuery
// and records the outcome without touching connection fields.
func (ci *copyIn) readResult() {
	defer ci.conn.clearActiveCopy(ci)
	defer close(ci.done)
	ci.conn.backgroundReader.Store(true)
	defer ci.conn.backgroundReader.Store(false)
	defer func() {
		if recovered := recover(); recovered != nil {
			ci.setErr(uncertain(fmt.Errorf("kingbase: notice handler panicked: %v", recovered)))
			ci.markBad()
		}
	}()
	var firstErr error
	var status byte
	var completed bool
	for {
		typ, payload, err := ci.conn.reader.ReadMessage()
		if err != nil {
			ci.setErr(commandError(firstErr, uncertain(fmt.Errorf("kingbase: read COPY completion: %w", err))))
			ci.markBad()
			return
		}
		if handled, err := ci.conn.handleAsync(typ, payload); handled {
			if err != nil {
				ci.setErr(commandError(firstErr, uncertain(err)))
				ci.markBad()
				return
			}
			continue
		}
		switch typ {
		case wire.MsgCommandComplete:
			tag, err := wire.DecodeCommandComplete(payload)
			if err != nil {
				ci.setErr(commandError(firstErr, uncertain(fmt.Errorf("kingbase: malformed CommandComplete: %w", err))))
				ci.markBad()
				return
			}
			if affected, ok := parseCommandTag(tag); ok {
				ci.mu.Lock()
				ci.affected = affected
				ci.mu.Unlock()
			}
			completed = true
		case wire.MsgErrorResponse:
			if firstErr == nil {
				firstErr = serverError(payload)
			}
		case wire.MsgReadyForQuery:
			if len(payload) != 1 {
				ci.setErr(uncertain(errors.New("kingbase: malformed ReadyForQuery during COPY")))
				ci.markBad()
				return
			}
			status = payload[0]
			ci.mu.Lock()
			ci.status = status
			ci.mu.Unlock()
			switch {
			case firstErr != nil:
				ci.setErr(firstErr)
				// The server has ended copy-in mode and issued ReadyForQuery;
				// late CopyData/CopyDone messages are dropped by the protocol.
				// Keep the synchronized connection so the caller can apply its
				// own transaction decision (architecture §10.3).
			case !completed:
				ci.setErr(uncertain(errCopyNoCompletion))
				ci.markBad()
			}
			return
		default:
			ci.setErr(uncertain(fmt.Errorf("kingbase: unexpected message %q while completing COPY", typ)))
			ci.markBad()
			return
		}
	}
}

// arm applies the caller context to the stream: a deadline and a watcher that
// interrupts a stalled read or write.
func (ci *copyIn) arm(ctx context.Context) {
	ci.disarm()
	socket := ci.conn.netConn
	if socket == nil {
		return
	}
	deadline, hasDeadline := ctx.Deadline()
	if hasDeadline {
		_ = socket.SetDeadline(deadline)
	} else {
		_ = socket.SetDeadline(time.Time{})
	}
	stop := context.AfterFunc(ctx, func() { _ = socket.SetDeadline(time.Unix(1, 0)) })
	ci.mu.Lock()
	ci.stop = stop
	ci.deadline = hasDeadline
	ci.mu.Unlock()
}

// boundCompletion makes the wait for the server's terminal state finite when the
// row context did not supply a deadline.
func (ci *copyIn) boundCompletion() {
	ci.mu.Lock()
	hasDeadline := ci.deadline
	ci.mu.Unlock()
	if hasDeadline {
		return
	}
	if socket := ci.conn.netConn; socket != nil {
		_ = socket.SetDeadline(time.Now().Add(copyInCompletionTimeout))
	}
}

// disarm drops the row context and its socket deadline.
func (ci *copyIn) disarm() {
	ci.mu.Lock()
	stop := ci.stop
	ci.stop = nil
	// The row context's deadline left with the socket deadline, so a later
	// completion wait installs its own bound instead of believing one is armed.
	ci.deadline = false
	ci.mu.Unlock()
	if stop != nil {
		stop()
	}
	if ci.conn.netConn != nil {
		_ = ci.conn.netConn.SetDeadline(time.Time{})
	}
}

func (ci *copyIn) doneClosed() bool {
	select {
	case <-ci.done:
		return true
	default:
		return false
	}
}

func (ci *copyIn) setErr(err error) {
	if err == nil {
		return
	}
	ci.mu.Lock()
	if ci.err == nil {
		ci.err = err
	}
	ci.mu.Unlock()
}

func (ci *copyIn) resultError() error {
	ci.mu.Lock()
	defer ci.mu.Unlock()
	return ci.err
}

func (ci *copyIn) markBad() {
	ci.mu.Lock()
	ci.bad = true
	ci.mu.Unlock()
}

func (ci *copyIn) badConn() bool {
	ci.mu.Lock()
	defer ci.mu.Unlock()
	return ci.bad
}

func (ci *copyIn) rowsAffected() int64 {
	ci.mu.Lock()
	defer ci.mu.Unlock()
	return ci.affected
}

// appendCopyValue renders one COPY text value with the statement's own NULL
// marker and delimiter; text and byte values escape the COPY control characters
// and that delimiter. A nil field is never a visible string, so an empty string
// stays an empty field.
func appendCopyValue(buf []byte, nullMarker string, delimiter byte, value driver.Value) ([]byte, error) {
	if value == nil {
		// The marker is compared literally by the server, so it is written as
		// configured rather than escaped as text.
		return append(buf, nullMarker...), nil
	}
	if _, isBytes := value.([]byte); isBytes {
		// A byte slice has no spelling the driver can verify without the target
		// column type: sending it literally corrupts bytea escapes, and
		// hex-encoding it would corrupt a text column.
		return nil, errCopyByteValue
	}
	text, err := encodeParameter(value)
	if err != nil {
		return nil, err
	}
	start := len(buf)
	buf = appendCopyText(buf, text, delimiter)
	// The server matches the NULL marker against the raw field text before it
	// unescapes, so a field whose escaped form equals the marker would import
	// as NULL. Reject it instead of silently losing the value.
	if string(buf[start:]) == nullMarker {
		return nil, errCopyNullMarker
	}
	return buf, nil
}

// appendCopyText escapes backslash, newline, carriage return and tab, which are
// the COPY text-format metacharacters, plus the statement's delimiter so a value
// can never end its field early. The delimiter takes an octal escape: a
// backslash followed by the delimiter itself is special for some bytes (n, r,
// t, b, f, v, x and the octal digits), while the server consumes an octal
// escape unit without testing its digits against the delimiter.
func appendCopyText(buf, text []byte, delimiter byte) []byte {
	for _, c := range text {
		switch c {
		case '\\':
			buf = append(buf, '\\', '\\')
		case '\n':
			buf = append(buf, '\\', 'n')
		case '\r':
			buf = append(buf, '\\', 'r')
		case '\t':
			buf = append(buf, '\\', 't')
		default:
			if c == delimiter {
				buf = append(buf, '\\', '0'+((c>>6)&7), '0'+((c>>3)&7), '0'+(c&7))
				continue
			}
			buf = append(buf, c)
		}
	}
	return buf
}

// currentCopy returns the COPY stream that owns the wire, if any.
func (c *conn) currentCopy() *copyIn {
	c.copyMu.Lock()
	defer c.copyMu.Unlock()
	return c.activeCopy
}

func (c *conn) setActiveCopy(ci *copyIn) {
	c.copyMu.Lock()
	c.activeCopy = ci
	c.copyMu.Unlock()
}

func (c *conn) clearActiveCopy(ci *copyIn) {
	c.copyMu.Lock()
	if c.activeCopy == ci {
		c.activeCopy = nil
	}
	c.copyMu.Unlock()
}
