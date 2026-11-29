package ssl

import (
	"context"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-acme/lego/v5/challenge/dns01"
	"github.com/miekg/dns"
)

const (
	rfc2136TestKeyName = "acme.example.test."
	rfc2136TestSecret  = "c2VjcmV0"
)

type rfc2136Update struct {
	hasTSIG bool
	zone    string
	update  []*dns.TXT
}

type rfc2136Server struct {
	addr    string
	updates chan rfc2136Update
	server  *dns.Server
	conn    net.PacketConn
}

func newRFC2136Server(t *testing.T, tsigSecret string) *rfc2136Server {
	t.Helper()

	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for test DNS server: %v", err)
	}
	testServer := &rfc2136Server{
		addr:    conn.LocalAddr().String(),
		updates: make(chan rfc2136Update, 4),
		conn:    conn,
	}
	testServer.server = &dns.Server{
		PacketConn: conn,
		MsgAcceptFunc: func(dns.Header) dns.MsgAcceptAction {
			return dns.MsgAccept
		},
		Handler: dns.HandlerFunc(func(writer dns.ResponseWriter, request *dns.Msg) {
			if request.Opcode != dns.OpcodeUpdate {
				response := new(dns.Msg)
				response.SetReply(request)
				if len(request.Question) > 0 && request.Question[0].Qtype == dns.TypeSOA {
					response.Answer = []dns.RR{&dns.SOA{
						Hdr:     dns.RR_Header{Name: "example.test.", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 60},
						Ns:      "ns1.example.test.",
						Mbox:    "hostmaster.example.test.",
						Serial:  1,
						Refresh: 60,
						Retry:   60,
						Expire:  60,
						Minttl:  60,
					}}
				}
				_ = writer.WriteMsg(response)
				return
			}

			update := rfc2136Update{zone: request.Question[0].Name}
			if signature := request.IsTsig(); signature != nil {
				update.hasTSIG = true
				wire, packErr := request.Pack()
				if tsigSecret == "" || packErr != nil || dns.TsigVerify(wire, tsigSecret, "", false) != nil || signature.Hdr.Name != rfc2136TestKeyName {
					response := new(dns.Msg)
					response.SetReply(request)
					response.Rcode = dns.RcodeNotAuth
					response.SetTsig(signature.Hdr.Name, signature.Algorithm, signature.Fudge, time.Now().Unix())
					response.IsTsig().Error = dns.RcodeBadSig
					if signed, _, err := dns.TsigGenerate(response, tsigSecret, signature.MAC, false); err == nil {
						_, _ = writer.Write(signed)
					}
					return
				}
			} else if tsigSecret != "" {
				response := new(dns.Msg)
				response.SetRcode(request, dns.RcodeRefused)
				_ = writer.WriteMsg(response)
				return
			}

			for _, rr := range request.Ns {
				if txt, ok := rr.(*dns.TXT); ok {
					update.update = append(update.update, txt)
				}
			}
			select {
			case testServer.updates <- update:
			default:
			}
			response := new(dns.Msg)
			response.SetReply(request)
			_ = writer.WriteMsg(response)
		}),
	}
	go func() { _ = testServer.server.ActivateAndServe() }()
	t.Cleanup(func() {
		_ = testServer.server.Shutdown()
		_ = testServer.conn.Close()
	})
	return testServer
}

func TestRFC2136SignedInsertAndExactRemove(t *testing.T) {
	for _, spelling := range []string{"DNSUPDATE", "RFC2136"} {
		t.Run(spelling, func(t *testing.T) {
			server := newRFC2136Server(t, rfc2136TestSecret)
			credentials := map[string]string{
				spelling + "_NAMESERVER":     server.addr,
				spelling + "_TSIG_KEY":       rfc2136TestKeyName,
				spelling + "_TSIG_SECRET":    rfc2136TestSecret,
				spelling + "_TSIG_ALGORITHM": dns.HmacSHA256,
				spelling + "_ZONES":          "example.test",
				spelling + "_DNS_TIMEOUT":    "2s",
			}
			provider, err := NewDNSChallengeProvider("rfc2136", credentials)
			if err != nil {
				t.Fatalf("construct RFC 2136 provider with %s credentials: %v", spelling, err)
			}

			const domain, token, keyAuth = "example.test", "token", "challenge-value"
			value := dns01.GetChallengeInfo(context.Background(), domain, keyAuth).Value
			if err := provider.Present(context.Background(), domain, token, keyAuth); err != nil {
				t.Fatalf("send signed INSERT: %v", err)
			}
			insert := receiveRFC2136Update(t, server)
			if !insert.hasTSIG || insert.zone != "example.test." || len(insert.update) != 2 {
				t.Fatalf("signed INSERT = %+v", insert)
			}
			assertRFC2136TXT(t, insert.update[0], "_acme-challenge.example.test.", dns.ClassANY, 0, "")
			assertRFC2136TXT(t, insert.update[1], "_acme-challenge.example.test.", dns.ClassINET, 120, value)

			if err := provider.CleanUp(context.Background(), domain, token, keyAuth); err != nil {
				t.Fatalf("send signed REMOVE: %v", err)
			}
			remove := receiveRFC2136Update(t, server)
			if !remove.hasTSIG || remove.zone != "example.test." || len(remove.update) != 1 {
				t.Fatalf("signed REMOVE = %+v", remove)
			}
			assertRFC2136TXT(t, remove.update[0], "_acme-challenge.example.test.", dns.ClassNONE, 0, value)
		})
	}
}

func TestRFC2136RejectsWrongTSIGKey(t *testing.T) {
	server := newRFC2136Server(t, rfc2136TestSecret)
	provider, err := NewDNSChallengeProvider("dnsupdate", map[string]string{
		"DNSUPDATE_NAMESERVER":     server.addr,
		"DNSUPDATE_TSIG_KEY":       rfc2136TestKeyName,
		"DNSUPDATE_TSIG_SECRET":    "d3Jvbmc=",
		"DNSUPDATE_TSIG_ALGORITHM": dns.HmacSHA256,
		"DNSUPDATE_ZONES":          "example.test",
		"DNSUPDATE_DNS_TIMEOUT":    "2s",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.Present(context.Background(), "example.test", "token", "challenge-value"); err == nil || (!strings.Contains(strings.ToUpper(err.Error()), "BADSIG") && !strings.Contains(strings.ToUpper(err.Error()), "AUTHENTICATION")) {
		t.Fatalf("wrong TSIG secret error = %v, want a TSIG authentication failure", err)
	}
}

func TestRFC2136SendsUnsignedUpdateWithoutTSIGCredentials(t *testing.T) {
	server := newRFC2136Server(t, "")
	provider, err := NewDNSChallengeProvider("dnsupdate", map[string]string{
		"DNSUPDATE_NAMESERVER":  server.addr,
		"DNSUPDATE_ZONES":       "example.test",
		"DNSUPDATE_DNS_TIMEOUT": "2s",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.Present(context.Background(), "example.test", "token", "challenge-value"); err != nil {
		t.Fatalf("unsigned update: %v", err)
	}
	update := receiveRFC2136Update(t, server)
	if update.hasTSIG || update.zone != "example.test." || len(update.update) != 2 {
		t.Fatalf("unsigned UPDATE = %+v", update)
	}
	value := dns01.GetChallengeInfo(context.Background(), "example.test", "challenge-value").Value
	assertRFC2136TXT(t, update.update[0], "_acme-challenge.example.test.", dns.ClassANY, 0, "")
	assertRFC2136TXT(t, update.update[1], "_acme-challenge.example.test.", dns.ClassINET, 120, value)
}

func TestRFC2136PortlessNameserverDefaultsToPort53(t *testing.T) {
	provider, err := NewDNSChallengeProvider("dnsupdate", map[string]string{
		"DNSUPDATE_NAMESERVER": "127.0.0.1",
	})
	if err != nil {
		t.Fatal(err)
	}
	value := reflect.ValueOf(provider)
	if value.Kind() == reflect.Pointer {
		value = value.Elem()
	}
	config := value.FieldByName("config")
	if !config.IsValid() || config.Kind() != reflect.Pointer || config.IsNil() {
		t.Fatalf("RFC 2136 provider config is unavailable: %T", provider)
	}
	nameserver := config.Elem().FieldByName("Nameserver")
	if !nameserver.IsValid() || nameserver.String() != net.JoinHostPort("127.0.0.1", "53") {
		t.Fatalf("portless nameserver resolved to %v, want 127.0.0.1:53", nameserver)
	}
}

func receiveRFC2136Update(t *testing.T, server *rfc2136Server) rfc2136Update {
	t.Helper()
	select {
	case update := <-server.updates:
		return update
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for DNS UPDATE")
		return rfc2136Update{}
	}
}

func assertRFC2136TXT(t *testing.T, record *dns.TXT, owner string, class uint16, ttl uint32, value string) {
	t.Helper()
	valueMatches := len(record.Txt) == 0 && value == "" || len(record.Txt) == 1 && record.Txt[0] == value
	if record.Hdr.Name != owner || record.Hdr.Rrtype != dns.TypeTXT || record.Hdr.Class != class || record.Hdr.Ttl != ttl || !valueMatches {
		t.Fatalf("TXT UPDATE record = %#v, want owner=%q class=%d ttl=%d value=%q", record, owner, class, ttl, value)
	}
}
