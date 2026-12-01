// SPDX-FileCopyrightText: 2026 Zextras <https://www.zextras.com>
//
// SPDX-License-Identifier: AGPL-3.0-only

package setup

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zextras/carbonio-configd/internal/bootstrap"
	"github.com/zextras/carbonio-configd/internal/sys"
	"github.com/zextras/carbonio-configd/internal/sys/systest"
)

type srvFakeDir struct {
	global  srvEntry
	servers map[string]srvEntry
	cos     map[string]srvEntry
	vips    []srvEntry
}

func (*srvFakeDir) Close() error { return nil }

func (d *srvFakeDir) Global() (srvEntry, error) { return d.global, nil }

func (d *srvFakeDir) Server(h string) (srvEntry, bool, error) {
	s, ok := d.servers[h]

	return s, ok, nil
}

func (d *srvFakeDir) COS(n string) (srvEntry, bool, error) {
	s, ok := d.cos[n]

	return s, ok, nil
}

func (d *srvFakeDir) ServerNames(filter string) ([]string, error) {
	attr, val, _ := strings.Cut(strings.Trim(filter, "()"), "=")

	var out []string

	for n, s := range d.servers {
		for _, v := range s.values(attr) {
			if v == val {
				out = append(out, n)
			}
		}
	}

	return out, nil
}

func (d *srvFakeDir) VIPDomains() ([]srvEntry, error) { return d.vips, nil }

func srvTestEnv(t *testing.T, dir *srvFakeDir) (*Env, *systest.Fakes, *bytes.Buffer) {
	t.Helper()

	e, fakes, out := testEnv(t)
	e.Cfg = &bootstrap.Config{}
	e.Cfg.Host.Hostname = "mail.example.com"
	e.Cfg.LDAP.Host = "mail.example.com"
	e.Cfg.LDAP.Port = 389
	e.Paths.LocalConfig = filepath.Join(t.TempDir(), "localconfig.xml")
	require.NoError(t, os.WriteFile(e.Paths.LocalConfig, []byte("<?xml version=\"1.0\"?><localconfig></localconfig>"), 0o600))

	e.kit = (&ldapFake{}).kit()

	old := srvOpenDir
	srvOpenDir = func(*Env) (srvDirectory, error) { return dir, nil }

	t.Cleanup(func() { srvOpenDir = old })

	return e, fakes, out
}

func srvEnabled(e *Env, pkgs ...string) {
	e.Facts.Installed, e.Facts.Enabled = map[string]bool{}, map[string]bool{}

	for _, p := range pkgs {
		e.Facts.Installed[p], e.Facts.Enabled[p] = true, true
	}
}

// provStdin returns the zmprov batch of the first runuser call.
func provStdin(fakes *systest.Fakes) *string {
	var s string

	fakes.Exec.OnPath("runuser", func(c *sys.Cmd) (sys.Result, error) {
		if c.Stdin != nil {
			b := new(bytes.Buffer)
			_, _ = b.ReadFrom(c.Stdin)
			s += b.String()
		}

		return sys.Result{}, nil
	})

	return &s
}

func TestSrvServicePorts_ProxyOffMovesProxyPorts(t *testing.T) {
	dir := &srvFakeDir{servers: map[string]srvEntry{}}
	e, _, _ := srvTestEnv(t, dir)
	srvEnabled(e, PkgCore, PkgAppserver)
	e.Cfg.Store.Ports = bootstrap.StorePorts{IMAP: 7143, IMAPS: 7993, POP3: 7110, POP3S: 7995, HTTP: 8080, HTTPS: 8443}
	e.Cfg.Proxy.Ports = bootstrap.ProxyPorts{IMAP: 7143, IMAPS: 7993, POP3: 7110, POP3S: 7995, HTTP: 8080, HTTPS: 8443}
	e.Cfg.Store.Mode = "https"

	s := StepConfigSetServicePorts()
	require.True(t, s.When(e))

	done, err := s.Done(e)
	require.NoError(t, err)
	assert.False(t, done)
	require.NoError(t, s.Apply(e))
	srv := provServerDN("mail.example.com")
	for attr, want := range map[string]string{
		"zimbraImapProxyBindPort": "143", "zimbraImapSSLProxyBindPort": "993", "zimbraPop3SSLBindPort": "7995",
		"zimbraPop3ProxyBindPort": "110", "zimbraPop3SSLProxyBindPort": "995", "zimbraMailProxyPort": "80",
		"zimbraMailSSLProxyPort": "443", "zimbraMailMode": "https",
	} {
		assert.Equal(t, []string{want}, provTestLDAP().values(srv, attr), attr)
	}

	lc, _ := e.LCValue("zimbra_mail_service_port")
	assert.Equal(t, "8080", lc)

	// With the node in that state the step is done.
	dir.servers["mail.example.com"] = srvEntry{
		"zimbraimapbindport": {"7143"}, "zimbraimapsslbindport": {"7993"}, "zimbraimapproxybindport": {"143"},
		"zimbraimapsslproxybindport": {"993"}, "zimbrapop3bindport": {"7110"}, "zimbrapop3sslbindport": {"7995"},
		"zimbrapop3proxybindport": {"110"}, "zimbrapop3sslproxybindport": {"995"}, "zimbramailport": {"8080"},
		"zimbramailsslport": {"8443"}, "zimbramailproxyport": {"80"}, "zimbramailsslproxyport": {"443"},
		"zimbramailmode": {"https"},
	}

	done, err = s.Done(e)
	require.NoError(t, err)
	assert.True(t, done)
}

func TestSrvServiceLists(t *testing.T) {
	dir := &srvFakeDir{servers: map[string]srvEntry{"mail.example.com": {
		"zimbraserviceenabled": {"service-discover", "stats"},
	}}}
	e, _, _ := srvTestEnv(t, dir)
	srvEnabled(e, PkgCore, PkgAppserver, PkgMTA, "carbonio-clamav", "carbonio-proxy")
	e.Facts.ServiceWebapp = true
	e.Cfg.MTA.Antispam = true
	e.Cfg.Proxy.WebEnabled = true

	require.NoError(t, StepConfigSetEnabledServices().Apply(e))

	enabled := provTestLDAP().values(provServerDN("mail.example.com"), "zimbraServiceEnabled")
	assert.Subset(t, enabled, []string{"stats", "service", "mailbox", "amavis", "antispam", "proxy", "service-discover", "antivirus"})
	assert.Contains(t, provTestLDAP().values(provServerDN("mail.example.com"), "zimbraServiceInstalled"), "service-discover")
	assert.NotContains(t, enabled, "opendkim")
	assert.NotContains(t, enabled, "cbpolicyd")
}

func TestSrvServiceLists_DoesNotIntroduceServiceDiscoverAndDropsIdleProxy(t *testing.T) {
	dir := &srvFakeDir{servers: map[string]srvEntry{"mail.example.com": {}}}
	e, _, _ := srvTestEnv(t, dir)
	srvEnabled(e, PkgCore, "carbonio-proxy")

	lf := &ldapFake{}
	e.kit = lf.kit()

	require.NoError(t, StepConfigSetEnabledServices().Apply(e))

	enabled := provTestLDAP().values(provServerDN("mail.example.com"), "zimbraServiceEnabled")
	assert.NotContains(t, enabled, "service-discover")
	assert.NotContains(t, enabled, "proxy")

	// zmiptool runs after the batch, in-process: it binds to the directory.
	assert.Equal(t, []string{"bind uid=zimbra,cn=admins,cn=zimbra"}, lf.events)
}

func TestSrvProxyPrefs_DisablesIdleProxyAndSkipsPublicHostnameWhenSet(t *testing.T) {
	dir := &srvFakeDir{global: srvEntry{"zimbrapublicservicehostname": {"x"}}, servers: map[string]srvEntry{}}
	e, fakes, _ := srvTestEnv(t, dir)
	srvEnabled(e, PkgCore, "carbonio-proxy")
	e.Cfg.Host.PublicHostname = "public.example.com"
	e.Cfg.Proxy.StrictServerName = true

	require.NoError(t, StepConfigSetProxyPrefs().Apply(e))
	assert.Equal(t, []string{"TRUE"},
		provTestLDAP().values(provServerDN("mail.example.com"), "zimbraReverseProxyStrictServerNameEnabled"))
	assert.Empty(t, provTestLDAP().values(provGlobalDN, "zimbraPublicServiceHostname"))
	assert.False(t, e.Facts.Enabled["carbonio-proxy"])

	for _, c := range fakes.Exec.Calls() {
		assert.NotContains(t, strings.Join(c.Args, " "), "zmproxyconfig")
	}
}

func TestSrvProxyPrefs_ProxyAttributes(t *testing.T) {
	dir := &srvFakeDir{global: srvEntry{}, servers: map[string]srvEntry{pcTestHost: pcEnt("zimbraServiceEnabled", "proxy")}}
	e, _, _ := srvTestEnv(t, dir)
	w := pcUseFake(t, e, "")
	srvEnabled(e, PkgCore, "carbonio-proxy")
	e.Cfg.Host.RequireInterprocessSecurity = true
	e.Cfg.Proxy.WebEnabled = true
	e.Cfg.Proxy.Mode = "redirect"
	e.Cfg.Store.Mode = "https"
	e.Cfg.Store.Ports = bootstrap.StorePorts{IMAP: 7143, IMAPS: 7993, POP3: 7110, POP3S: 7995, HTTP: 8080, HTTPS: 8443}
	e.Cfg.Proxy.Ports = bootstrap.ProxyPorts{IMAP: 143, IMAPS: 993, POP3: 110, POP3S: 995, HTTP: 80, HTTPS: 443}
	e.Cfg.Host.PublicHostname = "public.example.com"

	require.NoError(t, StepConfigSetProxyPrefs().Apply(e))

	// The mail proxy is switched off and the web proxy on, in one modify.
	require.Len(t, w.writes, 1)
	assert.Equal(t, pcMerge(pcMailPorts("7143:143:7993:993", "7110:110:7995:995"), pcWebPorts("8080:80:8443:443"),
		map[string]string{
			"zimbraReverseProxyMailEnabled": "FALSE", "zimbraReverseProxyMailMode": "redirect",
			"zimbraReverseProxyHttpEnabled": "TRUE", "zimbraReverseProxySSLToUpstreamEnabled": "TRUE",
		}), pcFlatten(w.writes[0].replace))
	assert.Equal(t, []string{"public.example.com"}, provTestLDAP().values(provGlobalDN, "zimbraPublicServiceHostname"))
	assert.True(t, e.Facts.Enabled["carbonio-proxy"])
}

// proxy.mode is set on the proxy server only when it differs from
// the global zimbraReverseProxyMailMode; unset or equal, the server inherits
// the global mode and a value it held is removed.
func TestSrvProxyPrefs_ProxyMailModeInheritsTheGlobalConfig(t *testing.T) {
	for name, tc := range map[string]struct {
		mode, stored string
		wantWrite    string // zimbraReverseProxyMailMode in the zmproxyconfig modify, "" for none
		wantRemoved  bool
	}{
		"unset inherits":                   {mode: "", wantWrite: ""},
		"equal to the global inherits":     {mode: "redirect", wantWrite: ""},
		"stale server value removed":       {mode: "redirect", stored: "https", wantRemoved: true},
		"unset removes a stale value":      {mode: "", stored: "https", wantRemoved: true},
		"different from the global is set": {mode: "https", wantWrite: "https"},
		// Already stored: zmproxyconfig writes only what changes, and it is not removed.
		"different from the global is kept": {mode: "https", stored: "https"},
	} {
		t.Run(name, func(t *testing.T) {
			server := pcEnt("zimbraServiceEnabled", "proxy")
			if tc.stored != "" {
				server["zimbrareverseproxymailmode"] = []string{tc.stored}
			}

			dir := &srvFakeDir{
				global:  srvEntry{"zimbrareverseproxymailmode": {"redirect"}},
				servers: map[string]srvEntry{pcTestHost: server},
			}
			e, _, _ := srvTestEnv(t, dir)
			w := pcUseFake(t, e, "")
			srvEnabled(e, PkgCore, "carbonio-proxy")
			e.Cfg.Host.RequireInterprocessSecurity = true
			e.Cfg.Proxy.WebEnabled = true
			e.Cfg.Proxy.Mode = tc.mode
			e.Cfg.Store.Ports = bootstrap.StorePorts{IMAP: 7143, IMAPS: 7993, POP3: 7110, POP3S: 7995, HTTP: 8080, HTTPS: 8443}
			e.Cfg.Proxy.Ports = bootstrap.ProxyPorts{IMAP: 143, IMAPS: 993, POP3: 110, POP3S: 995, HTTP: 80, HTTPS: 443}

			if tc.stored != "" {
				provTestLDAP().set(provServerDN(pcTestHost), "zimbraReverseProxyMailMode", tc.stored)
			}

			require.NoError(t, StepConfigSetProxyPrefs().Apply(e))

			require.Len(t, w.writes, 1)
			got, set := pcFlatten(w.writes[0].replace)["zimbraReverseProxyMailMode"]
			assert.Equal(t, tc.wantWrite != "", set)
			assert.Equal(t, tc.wantWrite, got)

			stored := provTestLDAP().values(provServerDN(pcTestHost), "zimbraReverseProxyMailMode")
			switch {
			case tc.wantRemoved:
				assert.Empty(t, stored)
			case tc.stored != "":
				assert.Equal(t, []string{tc.stored}, stored)
			}
		})
	}
}

func TestSrvStoreDefaults_JoinsLookupTargetsOnlyWhenNoneExist(t *testing.T) {
	for name, tc := range map[string]struct {
		global  srvEntry
		servers map[string]srvEntry
		wantALT bool
	}{
		"nothing set": {srvEntry{}, map[string]srvEntry{}, true},
		"other store is target": {
			srvEntry{}, map[string]srvEntry{"other": {"zimbrareverseproxylookuptarget": {"TRUE"}}}, false,
		},
		"attribute set without us": {
			srvEntry{"zimbrareverseproxyavailablelookuptargets": {"other"}}, map[string]srvEntry{}, true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, _, _ := srvTestEnv(t, &srvFakeDir{global: tc.global, servers: tc.servers})
			srvEnabled(e, PkgCore, PkgAppserver)
			e.Facts.NewInstall, e.Facts.ServiceWebapp = true, true

			require.NoError(t, StepConfigSetStoreDefaults().Apply(e))
			assert.Equal(t, tc.wantALT,
				len(provTestLDAP().values(provGlobalDN, "zimbraReverseProxyAvailableLookupTargets")) > 0)
			assert.Equal(t, []string{"mail.example.com"}, provTestLDAP().values(provGlobalDN, "zimbraReverseProxyUpstreamEwsServers"))

			srv := provServerDN("mail.example.com")
			assert.Equal(t, []string{"TRUE"}, provTestLDAP().values(srv, "zimbraReverseProxyLookupTarget"))
			assert.Equal(t, []string{"TRUE"}, provTestLDAP().values(srv, "zimbraMtaAuthTarget"))
		})
	}
}

func TestSrvLCValues_NewInstallAndDone(t *testing.T) {
	e, fakes, _ := srvTestEnv(t, &srvFakeDir{})
	srvEnabled(e, PkgCore, PkgAppserver)
	e.Facts.NewInstall, e.Facts.ServiceWebapp = true, true
	e.Cfg.Store.MailboxdMemoryMB = 2048
	e.Cfg.Host.RequireInterprocessSecurity = true
	e.Cfg.Notifications.AVNotifyUser = "av@example.org"
	fakes.Exec.OnPath("id", func(c *sys.Cmd) (sys.Result, error) {
		_, _ = c.Stdout.Write([]byte("999\n"))

		return sys.Result{}, nil
	})

	s := StepConfigLCValues()
	done, err := s.Done(e)
	require.NoError(t, err)
	assert.False(t, done)
	require.NoError(t, s.Apply(e))

	lc := srvLCFile(e)
	assert.Equal(t, "ldap://mail.example.com:389", lc["ldap_master_url"])
	assert.Equal(t, "1", lc["ldap_starttls_supported"])
	assert.Equal(t, "false", lc["zimbra_zmprov_default_to_ldap"])
	assert.Equal(t, "2048", lc["mailboxd_java_heap_size"])
	assert.Equal(t, "example.org", lc["av_notify_domain"])
	assert.Equal(t, "999", lc["zimbra_uid"])
	assert.Equal(t, "uid=zimbra,cn=admins,cn=zimbra", lc["zimbra_ldap_userdn"])
	assert.Len(t, lc["mailboxd_keystore_password"], 10)
	assert.NotContains(t, lc, "ldap_dit_base_dn_config")

	done, err = s.Done(e)
	require.NoError(t, err)
	assert.True(t, done)

	// A second apply keeps the generated keystore password.
	pw := lc["mailboxd_keystore_password"]
	require.NoError(t, s.Apply(e))
	assert.Equal(t, pw, srvLCFile(e)["mailboxd_keystore_password"])
}

func TestSrvLCValues_LDAPS(t *testing.T) {
	e, _, _ := srvTestEnv(t, &srvFakeDir{})
	srvEnabled(e, PkgCore)
	e.Facts.NewInstall = true
	e.Cfg.LDAP.Port = 636

	want := srvLCValues(e)
	assert.Equal(t, "ldaps://mail.example.com:636", want["ldap_url"])
	assert.Equal(t, "0", want["ldap_starttls_supported"])
	assert.Equal(t, "true", want["zimbra_zmprov_default_to_ldap"])
}

func TestSrvCreateServerEntry_OrderByReplica(t *testing.T) {
	dir := &srvFakeDir{servers: map[string]srvEntry{}}
	e, _, _ := srvTestEnv(t, dir)
	srvEnabled(e, PkgCore, srvPkgDirectory)
	e.Cfg.Roles = []string{bootstrap.RoleDirectoryServer}
	e.Cfg.Host.IPMode = "ipv4"
	require.NoError(t, provTestLDAP().Delete(provServerDN("mail.example.com")))

	assert.True(t, StepConfigCreateServerEntry().When(e))
	assert.False(t, StepConfigCreateServerEntryReplica().When(e))

	e.Cfg.LDAP.ReplicationType = bootstrap.ReplicationReplica
	assert.False(t, StepConfigCreateServerEntry().When(e))
	assert.True(t, StepConfigCreateServerEntryReplica().When(e))

	s := StepConfigCreateServerEntry()
	require.NoError(t, s.Apply(e))
	assert.Equal(t, []string{"zimbraServer"}, provTestLDAP().values(provServerDN("mail.example.com"), "objectClass"))
	assert.Equal(t, []string{"ipv4"}, provTestLDAP().values(provServerDN("mail.example.com"), "zimbraIPMode"))

	dir.servers["mail.example.com"] = srvEntry{"zimbraipmode": {"ipv4"}}
	done, err := s.Done(e)
	require.NoError(t, err)
	assert.True(t, done)
}

func TestSrvSetProxyBits_OnlyMissing(t *testing.T) {
	e, _, _ := srvTestEnv(t, &srvFakeDir{global: srvEntry{"zimbrareverseproxyiploginlimit": {"5"}}})
	srvEnabled(e, PkgCore, srvPkgDirectory)

	require.NoError(t, StepSetProxyBits().Apply(e))
	assert.Empty(t, provTestLDAP().values(provGlobalDN, "zimbraReverseProxyIPLoginLimit"), "the one that is set is left alone")
	assert.Equal(t, []string{"3600"}, provTestLDAP().values(provGlobalDN, "zimbraReverseProxyIPLoginLimitTime"))

	e.Facts.NewInstall = true
	assert.False(t, StepSetProxyBits().When(e))
}

func TestSrvHostPool_AddsIDOnce(t *testing.T) {
	const id1, id2 = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"

	dir := &srvFakeDir{
		servers: map[string]srvEntry{"mail.example.com": {"zimbraid": {id2}}},
		cos:     map[string]srvEntry{"default": {"zimbramailhostpool": {id1}}},
	}
	e, _, _ := srvTestEnv(t, dir)
	for id, host := range map[string]string{id1: "pool1.example.com", id2: "mail.example.com"} {
		provTestLDAP().set(provServerDN(host), "objectClass", "zimbraServer")
		provTestLDAP().set(provServerDN(host), "zimbraId", id)
		provTestLDAP().set(provServerDN(host), "zimbraServiceEnabled", "service")
		provTestLDAP().set(provServerDN(host), "zimbraServiceHostname", host)
	}
	provTestLDAP().set("cn=default,cn=cos,cn=zimbra", "zimbraMailHostPool", id1)
	s := StepAddServerToHostPool()

	done, err := s.Done(e)
	require.NoError(t, err)
	assert.False(t, done)
	require.NoError(t, s.Apply(e))
	assert.Equal(t, []string{id1, id2}, provTestLDAP().values("cn=default,cn=cos,cn=zimbra", "zimbraMailHostPool"))

	dir.cos["default"] = srvEntry{"zimbramailhostpool": {id1, id2}}
	done, err = s.Done(e)
	require.NoError(t, err)
	assert.True(t, done)
}

func TestSrvProxyPortsOnExisting_Condition(t *testing.T) {
	e, _, _ := srvTestEnv(t, &srvFakeDir{servers: map[string]srvEntry{}})
	srvEnabled(e, PkgCore, "carbonio-proxy")
	e.Cfg.Proxy.WebEnabled = true
	e.Cfg.Proxy.Ports = bootstrap.ProxyPorts{HTTP: 80, HTTPS: 443}
	s := StepSetProxyPortsOnExisting()

	assert.True(t, s.When(e))
	require.NoError(t, s.Apply(e))
	assert.Equal(t, []string{"80"}, provTestLDAP().values(provServerDN("mail.example.com"), "zimbraMailProxyPort"))
	assert.Equal(t, []string{"443"}, provTestLDAP().values(provServerDN("mail.example.com"), "zimbraMailSSLProxyPort"))

	e.Facts.NewInstall = true
	assert.False(t, s.When(e))
}

func TestSrvWarnDeprecatedVirtualIPs(t *testing.T) {
	dir := &srvFakeDir{
		global: srvEntry{"zimbrareverseproxysnienabled": {"FALSE"}},
		vips:   []srvEntry{{"zimbradomainname": {"a.example.com"}, "zimbravirtualipaddress": {"10.0.0.1", "10.0.0.2"}}},
	}
	e, _, out := srvTestEnv(t, dir)

	require.NoError(t, StepWarnDeprecatedVirtualIPs().Apply(e))
	assert.Contains(t, out.String(), "domain a.example.com has zimbraVirtualIPAddress set (10.0.0.1, 10.0.0.2)")
	assert.Contains(t, out.String(), "zimbraReverseProxySNIEnabled is FALSE")
}

func TestSrvKeyboardAndTimezoneConditions(t *testing.T) {
	e, _, _ := srvTestEnv(t, &srvFakeDir{})
	srvEnabled(e, PkgCore, PkgAppserver, srvPkgDirectory)
	e.Cfg.Host.Timezone = "Europe/Rome"

	assert.True(t, StepConfigSetKeyboardShortcutsPref().When(e))
	assert.True(t, StepConfigSetTimeZonePref().When(e))
	assert.True(t, StepSetSkinLogoURL().When(e))

	e.Facts.NewInstall = true
	assert.False(t, StepConfigSetKeyboardShortcutsPref().When(e))

	// A replica records the stage without writing the master's COS.
	e.Cfg.LDAP.Host = "other.example.com"
	assert.True(t, StepConfigSetTimeZonePref().When(e))
	done, err := StepConfigSetTimeZonePref().Done(e)
	require.NoError(t, err)
	assert.True(t, done)
}
