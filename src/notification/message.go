package notification

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"strings"
	"time"
)

type builtMessage struct {
	data         []byte
	envelopeFrom string
}

func buildMessage(cfg Config, message Message) (builtMessage, error) {
	if hasHeaderBreak(cfg.FromName) || hasHeaderBreak(cfg.FromEmail) || hasHeaderBreak(message.To) || hasHeaderBreak(message.ReplyTo) || hasHeaderBreak(message.Subject) {
		return builtMessage{}, fmt.Errorf("email header contains CR or LF")
	}
	fromAddress, err := parseSingleAddress(cfg.FromEmail)
	if err != nil {
		return builtMessage{}, fmt.Errorf("invalid From address: %w", err)
	}
	toAddress, err := parseSingleAddress(message.To)
	if err != nil {
		return builtMessage{}, fmt.Errorf("invalid To address: %w", err)
	}
	if strings.TrimSpace(message.Subject) == "" {
		return builtMessage{}, fmt.Errorf("subject cannot be empty")
	}
	if strings.TrimSpace(message.Plain) == "" {
		return builtMessage{}, fmt.Errorf("plain-text body cannot be empty")
	}
	if message.HTML == "" && !message.TextOnly {
		message.HTML = plainTextHTML(message.Plain)
	}
	if cfg.FQDN == "" {
		cfg.FQDN = "localhost"
	}
	if hasHeaderBreak(cfg.FQDN) {
		return builtMessage{}, fmt.Errorf("invalid Message-ID domain")
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return builtMessage{}, fmt.Errorf("generate Message-ID: %w", err)
	}
	boundaryBytes := make([]byte, 24)
	if _, err := rand.Read(boundaryBytes); err != nil {
		return builtMessage{}, fmt.Errorf("generate MIME boundary: %w", err)
	}
	boundary := fmt.Sprintf("quotes-%x", boundaryBytes)
	from := (&mail.Address{Name: cfg.FromName, Address: fromAddress}).String()
	if message.ReplyTo == "" {
		message.ReplyTo = cfg.ReplyTo
	}
	replyTo := ""
	if message.ReplyTo != "" {
		address, err := parseSingleAddress(message.ReplyTo)
		if err != nil {
			return builtMessage{}, fmt.Errorf("invalid Reply-To address: %w", err)
		}
		replyTo = "Reply-To: " + address + "\r\n"
	}
	subject := message.Subject
	if !isASCII(subject) {
		subject = mime.QEncoding.Encode("UTF-8", subject)
	}
	date := cfg.Now
	if date == nil {
		date = time.Now
	}
	var body bytes.Buffer
	bodyType := ""
	if message.TextOnly {
		bodyType = "text/plain; charset=UTF-8"
		if err := writeQuotedPrintable(&body, message.Plain); err != nil {
			return builtMessage{}, fmt.Errorf("encode text body: %w", err)
		}
	} else {
		multipartWriter := multipart.NewWriter(&body)
		if err := multipartWriter.SetBoundary(boundary); err != nil {
			return builtMessage{}, fmt.Errorf("set MIME boundary: %w", err)
		}
		plainHeader := make(textproto.MIMEHeader)
		plainHeader.Set("Content-Type", "text/plain; charset=UTF-8")
		plainHeader.Set("Content-Transfer-Encoding", "quoted-printable")
		plainPart, err := multipartWriter.CreatePart(toMIMEHeader(plainHeader))
		if err != nil {
			return builtMessage{}, fmt.Errorf("create text part: %w", err)
		}
		if err := writeQuotedPrintable(plainPart, message.Plain); err != nil {
			return builtMessage{}, fmt.Errorf("encode text part: %w", err)
		}
		htmlHeader := make(textproto.MIMEHeader)
		htmlHeader.Set("Content-Type", "text/html; charset=UTF-8")
		htmlHeader.Set("Content-Transfer-Encoding", "quoted-printable")
		htmlPart, err := multipartWriter.CreatePart(toMIMEHeader(htmlHeader))
		if err != nil {
			return builtMessage{}, fmt.Errorf("create HTML part: %w", err)
		}
		if err := writeQuotedPrintable(htmlPart, message.HTML); err != nil {
			return builtMessage{}, fmt.Errorf("encode HTML part: %w", err)
		}
		if err := multipartWriter.Close(); err != nil {
			return builtMessage{}, fmt.Errorf("finish MIME message: %w", err)
		}
		bodyType = "multipart/alternative; boundary=\"" + boundary + "\""
	}
	if len(message.Attachment) > 0 {
		alternative := append([]byte(nil), body.Bytes()...)
		body.Reset()
		mixedWriter := multipart.NewWriter(&body)
		mixedBoundary := fmt.Sprintf("quotes-mixed-%x", boundaryBytes)
		if err := mixedWriter.SetBoundary(mixedBoundary); err != nil {
			return builtMessage{}, fmt.Errorf("set mixed MIME boundary: %w", err)
		}
		alternativeHeader := make(textproto.MIMEHeader)
		alternativeHeader.Set("Content-Type", bodyType)
		alternativePart, err := mixedWriter.CreatePart(alternativeHeader)
		if err != nil {
			return builtMessage{}, fmt.Errorf("create alternative MIME part: %w", err)
		}
		if _, err := alternativePart.Write(alternative); err != nil {
			return builtMessage{}, fmt.Errorf("write alternative MIME part: %w", err)
		}
		attachmentHeader := make(textproto.MIMEHeader)
		attachmentType := message.AttachmentType
		if attachmentType == "" {
			attachmentType = "application/octet-stream"
		}
		attachmentHeader.Set("Content-Type", attachmentType+`; name="security-report.enc"`)
		attachmentHeader.Set("Content-Disposition", `attachment; filename="security-report.enc"`)
		attachmentHeader.Set("Content-Transfer-Encoding", "base64")
		attachmentPart, err := mixedWriter.CreatePart(attachmentHeader)
		if err != nil {
			return builtMessage{}, fmt.Errorf("create attachment MIME part: %w", err)
		}
		if err := writeBase64Wrapped(attachmentPart, message.Attachment); err != nil {
			return builtMessage{}, fmt.Errorf("encode attachment: %w", err)
		}
		if err := mixedWriter.Close(); err != nil {
			return builtMessage{}, fmt.Errorf("finish mixed MIME message: %w", err)
		}
		bodyType = "multipart/mixed; boundary=\"" + mixedBoundary + "\""
	}
	var out bytes.Buffer
	for _, header := range []struct{ name, value string }{{"From", from}, {"To", toAddress}, {"Reply-To", strings.TrimSpace(strings.TrimPrefix(replyTo, "Reply-To: "))}, {"Subject", subject}, {"Date", date().Format("Mon, 02 Jan 2006 15:04:05 -0700")}, {"Message-ID", "<" + base64.RawURLEncoding.EncodeToString(id[:]) + "@" + cfg.FQDN + ">"}, {"MIME-Version", "1.0"}, {"Auto-Submitted", "auto-generated"}, {"Content-Type", bodyType}} {
		if header.name == "Reply-To" && header.value == "" {
			continue
		}
		if err := writeHeader(&out, header.name, header.value); err != nil {
			return builtMessage{}, err
		}
	}
	out.WriteString("\r\n")
	if _, err := out.Write(body.Bytes()); err != nil {
		return builtMessage{}, fmt.Errorf("assemble MIME message: %w", err)
	}
	if !bytes.HasSuffix(out.Bytes(), []byte("\r\n")) {
		out.WriteString("\r\n")
	}
	if err := validateLineLengths(out.Bytes()); err != nil {
		return builtMessage{}, err
	}
	return builtMessage{data: out.Bytes(), envelopeFrom: fromAddress}, nil
}

func writeBase64Wrapped(destination io.Writer, value []byte) error {
	for len(value) > 0 {
		count := 57
		if len(value) < count {
			count = len(value)
		}
		line := make([]byte, base64.StdEncoding.EncodedLen(count))
		base64.StdEncoding.Encode(line, value[:count])
		if _, err := destination.Write(line); err != nil {
			return err
		}
		if _, err := io.WriteString(destination, "\r\n"); err != nil {
			return err
		}
		value = value[count:]
	}
	return nil
}

func parseSingleAddress(raw string) (string, error) {
	if hasHeaderBreak(raw) {
		return "", fmt.Errorf("address contains CR or LF")
	}
	parsed, err := mail.ParseAddress(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	if parsed.Address == "" || strings.ContainsAny(parsed.Address, ",;\r\n") {
		return "", fmt.Errorf("exactly one address is required")
	}
	return parsed.Address, nil
}

func writeQuotedPrintable(destination io.Writer, value string) error {
	writer := quotedprintable.NewWriter(destination)
	if _, err := io.WriteString(writer, value); err != nil {
		_ = writer.Close()
		return err
	}
	return writer.Close()
}

func toMIMEHeader(header textproto.MIMEHeader) textproto.MIMEHeader {
	result := make(textproto.MIMEHeader, len(header))
	for key, values := range header {
		result[key] = values
	}
	return result
}

func writeHeader(destination *bytes.Buffer, name, value string) error {
	if hasHeaderBreak(name) || hasHeaderBreak(value) {
		return fmt.Errorf("email header contains CR or LF")
	}
	words := strings.Fields(value)
	destination.WriteString(name + ":")
	lineLength := len(name) + 1
	for _, word := range words {
		if lineLength+1+len(word) > 78 && lineLength > len(name)+1 {
			destination.WriteString("\r\n ")
			lineLength = 1
		} else {
			destination.WriteByte(' ')
			lineLength++
		}
		destination.WriteString(word)
		lineLength += len(word)
	}
	destination.WriteString("\r\n")
	return nil
}

func validateLineLengths(message []byte) error {
	for _, line := range bytes.Split(message, []byte("\r\n")) {
		if len(line) > 998 {
			return fmt.Errorf("MIME line exceeds the RFC 5322 998-octet limit")
		}
		if bytes.Contains(line, []byte("\n")) || bytes.Contains(line, []byte("\r")) {
			return fmt.Errorf("message contains non-CRLF line endings")
		}
	}
	return nil
}

func hasHeaderBreak(value string) bool { return strings.ContainsAny(value, "\r\n") }

func isASCII(value string) bool {
	for _, character := range value {
		if character > 127 {
			return false
		}
	}
	return true
}
