// Copyright (C) 2014 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package api

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/calmh/incontainer"
	"github.com/julienschmidt/httprouter"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/thejerf/suture/v4"
	"github.com/vitrun/qart/qr"
	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"

	"github.com/syncthing/syncthing/internal/db"
	"github.com/syncthing/syncthing/internal/slogutil"
	"github.com/syncthing/syncthing/lib/build"
	"github.com/syncthing/syncthing/lib/config"
	"github.com/syncthing/syncthing/lib/connections"
	"github.com/syncthing/syncthing/lib/discover"
	"github.com/syncthing/syncthing/lib/events"
	"github.com/syncthing/syncthing/lib/fs"
	"github.com/syncthing/syncthing/lib/locations"
	"github.com/syncthing/syncthing/lib/model"
	"github.com/syncthing/syncthing/lib/protocol"
	"github.com/syncthing/syncthing/lib/rand"
	"github.com/syncthing/syncthing/lib/svcutil"
	"github.com/syncthing/syncthing/lib/tlsutil"
	"github.com/syncthing/syncthing/lib/upgrade"
	"github.com/syncthing/syncthing/lib/ur"
)

const (
	// Default mask excludes these very noisy event types to avoid filling the pipe.
	// ItemStarted/ItemFinished fire once per synced file, so a large sync
	// would fill the 1000-entry event ring with per-file noise and push out
	// rarer events before the GUI polls. Clients that need per-file
	// progress can still request them explicitly via ?events=.
	DefaultEventMask   = events.AllEvents &^ events.LocalChangeDetected &^ events.RemoteChangeDetected &^ events.ItemStarted &^ events.ItemFinished
	DiskEventMask      = events.LocalChangeDetected | events.RemoteChangeDetected
	EventSubBufferSize = 1000
	// eventSubIdleTimeout bounds how long an ad-hoc event subscription
	// (one per distinct ?events= mask) may sit unused before
	// getEventSub reclaims it; maxEventSubs bounds how many ad-hoc
	// subscriptions may exist at once. Without these, every distinct
	// mask leaked a logger subscription, a polling goroutine and a
	// 1000-event ring forever. The default and disk masks are exempt:
	// the GUI long-polls them continuously, and a fresh subscription
	// would lose the event IDs its `since` cursor refers to.
	eventSubIdleTimeout   = time.Hour
	maxEventSubs          = 32
	defaultEventTimeout   = time.Minute
	httpsCertLifetimeDays = 820
	// maxRequestBodySize bounds how much a single API request body may
	// allocate: the unbounded io.ReadAll calls used to read the whole
	// body into memory. 1 MiB is far above any legitimate payload here
	// (config JSON, ignore lists and version-restore maps are at most
	// tens to low hundreds of KiB in practice), while a larger body is
	// either a mistake or abuse. Login has its own, smaller cap
	// (maxLoginRequestSize).
	maxRequestBodySize = 1 << 20
	// maxRandomStringLength bounds /rest/svc/random/string: rand.String
	// grows a builder by the requested length, so an unbounded length
	// allocates arbitrarily much memory for a string nobody needs
	// longer than this.
	maxRandomStringLength = 1024
	// maxCPUProfileDuration bounds /rest/system/cpu: an unbounded
	// duration pins a handler (and the client connection) for hours.
	// 60s is twice the default profile length and already longer than
	// most clients will wait for a single request.
	maxCPUProfileDuration = time.Minute
)

type service struct {
	suture.Service

	id                   protocol.DeviceID
	idStr                string                       // cached id.String(); the device ID never changes at runtime
	idShortStr           string                       // cached id.Short().String()
	deviceIDStrs         map[protocol.DeviceID]string // cached DeviceID.String() for discovery; guarded by deviceIDStrsMut
	deviceIDStrsMut      sync.Mutex
	cfg                  config.Wrapper
	statics              *staticsServer
	model                model.Model
	eventSubs            map[events.EventType]events.BufferedSubscription
	eventSubsRaw         map[events.EventType]events.Subscription
	eventSubsLastUsed    map[events.EventType]time.Time
	eventSubsMut         sync.Mutex
	evLogger             events.Logger
	discoverer           discover.Manager
	connectionsService   connections.Service
	fss                  model.FolderSummaryService
	urService            *ur.Service
	noUpgrade            bool
	tlsDefaultCommonName string
	configChanged        chan struct{} // signals intentional listener close due to config change
	started              chan string   // signals startup complete by sending the listener address, for testing only
	startedOnce          chan struct{} // the service has started successfully at least once
	startupErr           error
	listenerAddr         net.Addr
	listenerAddrStr      string // cached listenerAddr.String(), set in Serve
	exitChan             chan *svcutil.FatalErr
	miscDB               *db.Typed
	shutdownTimeout      time.Duration

	guiErrors slogutil.Recorder
	systemLog slogutil.Recorder
}

var _ config.Verifier = &service{}

type Service interface {
	suture.Service
	config.Committer
	WaitForStart() error
}

func New(id protocol.DeviceID, cfg config.Wrapper, assetDir, tlsDefaultCommonName string, m model.Model, defaultSub, diskSub events.BufferedSubscription, evLogger events.Logger, discoverer discover.Manager, connectionsService connections.Service, urService *ur.Service, fss model.FolderSummaryService, errors, systemLog slogutil.Recorder, noUpgrade bool, miscDB *db.Typed) Service {
	return &service{
		id:         id,
		idStr:      id.String(),
		idShortStr: id.Short().String(),
		cfg:        cfg,
		statics:    newStaticsServer(cfg.GUI().Theme, assetDir),
		model:      m,
		eventSubs: map[events.EventType]events.BufferedSubscription{
			DefaultEventMask: defaultSub,
			DiskEventMask:    diskSub,
		},
		eventSubsRaw:         map[events.EventType]events.Subscription{},
		eventSubsLastUsed:    map[events.EventType]time.Time{},
		evLogger:             evLogger,
		discoverer:           discoverer,
		connectionsService:   connectionsService,
		fss:                  fss,
		urService:            urService,
		guiErrors:            errors,
		systemLog:            systemLog,
		noUpgrade:            noUpgrade,
		tlsDefaultCommonName: tlsDefaultCommonName,
		configChanged:        make(chan struct{}),
		startedOnce:          make(chan struct{}),
		exitChan:             make(chan *svcutil.FatalErr, 1),
		miscDB:               miscDB,
		shutdownTimeout:      100 * time.Millisecond,
	}
}

func (s *service) WaitForStart() error {
	<-s.startedOnce
	return s.startupErr
}

func (s *service) getListener(guiCfg config.GUIConfiguration) (net.Listener, error) {
	httpsCertFile := locations.Get(locations.HTTPSCertFile)
	httpsKeyFile := locations.Get(locations.HTTPSKeyFile)
	cert, err := tls.LoadX509KeyPair(httpsCertFile, httpsKeyFile)

	// If the certificate has expired or will expire in the next month, fail
	// it and generate a new one.
	if err == nil {
		err = shouldRegenerateCertificate(cert)
	}
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("Failed to load HTTPS certificate", slogutil.Error(err))
		}
		slog.Info("Creating new HTTPS certificate")

		// When generating the HTTPS certificate, use the system host name per
		// default. If that isn't available, use the "syncthing" default.
		var name string
		name, err = os.Hostname()
		if err != nil {
			name = s.tlsDefaultCommonName
		}
		name, err = sanitizedHostname(name)
		if err != nil {
			name = s.tlsDefaultCommonName
		}

		cert, err = tlsutil.NewCertificate(httpsCertFile, httpsKeyFile, name, httpsCertLifetimeDays, true)
	}
	if err != nil {
		return nil, err
	}
	tlsCfg := tlsutil.SecureDefaultWithTLS12()
	tlsCfg.Certificates = []tls.Certificate{cert}

	if guiCfg.Network() == "unix" {
		// When listening on a UNIX socket we should unlink before bind,
		// lest we get a "bind: address already in use". We don't
		// particularly care if this succeeds or not.
		os.Remove(guiCfg.Address())
	}
	rawListener, err := net.Listen(guiCfg.Network(), guiCfg.Address())
	if err != nil {
		return nil, err
	}

	if guiCfg.Network() == "unix" && guiCfg.UnixSocketPermissions() != 0 {
		// We should error if this fails under the assumption that these permissions are
		// required for operation.
		err = os.Chmod(guiCfg.Address(), guiCfg.UnixSocketPermissions())
		if err != nil {
			return nil, err
		}
	}

	listener := &tlsutil.DowngradingListener{
		Listener:  rawListener,
		TLSConfig: tlsCfg,
	}
	return listener, nil
}

func sendJSON(w http.ResponseWriter, jsonObject any) {
	w.Header().Set("Content-Type", "application/json")
	// Encoding might fail, in which case we should return a 500 with the
	// actual error. Encode marshals into an internal buffer before writing
	// anything, so a marshal failure leaves nothing sent yet and the 500
	// can still go out. A write failure means the client is gone already,
	// so there is nothing left to do.
	if err := json.NewEncoder(w).Encode(jsonObject); err != nil {
		// This Encode() can't fail though.
		var marshalerErr *json.MarshalerError
		var unsupportedTypeErr *json.UnsupportedTypeError
		var unsupportedValueErr *json.UnsupportedValueError
		if errors.As(err, &marshalerErr) || errors.As(err, &unsupportedTypeErr) || errors.As(err, &unsupportedValueErr) {
			bs, _ := json.Marshal(map[string]string{"error": err.Error()})
			http.Error(w, string(bs), http.StatusInternalServerError)
		}
	}
}

func (s *service) Serve(ctx context.Context) error {
	listener, err := s.getListener(s.cfg.GUI())
	if err != nil {
		select {
		case <-s.startedOnce:
			// We let this be a loud user-visible warning as it may be the only
			// indication they get that the GUI won't be available.
			slog.ErrorContext(ctx, "Failed to start API/GUI", slogutil.Error(err))

		default:
			// This is during initialization. A failure here should be fatal
			// as there will be no way for the user to communicate with us
			// otherwise anyway.
			s.startupErr = err
			close(s.startedOnce)
		}
		return err
	}

	if listener == nil {
		// Not much we can do here other than exit quickly. The supervisor
		// will log an error at some point.
		return nil
	}

	s.listenerAddr = listener.Addr()
	s.listenerAddrStr = s.listenerAddr.String()
	defer listener.Close()

	s.cfg.Subscribe(s)
	defer s.cfg.Unsubscribe(s)

	restMux := httprouter.New()

	// The GET handlers
	restMux.HandlerFunc(http.MethodGet, "/rest/cluster/pending/devices", s.getPendingDevices) // -
	restMux.HandlerFunc(http.MethodGet, "/rest/cluster/pending/folders", s.getPendingFolders) // [device]
	restMux.HandlerFunc(http.MethodGet, "/rest/db/completion", s.getDBCompletion)             // [device] [folder]
	restMux.HandlerFunc(http.MethodGet, "/rest/db/file", s.getDBFile)                         // folder file
	restMux.HandlerFunc(http.MethodGet, "/rest/db/ignores", s.getDBIgnores)                   // folder
	restMux.HandlerFunc(http.MethodGet, "/rest/db/need", s.getDBNeed)                         // folder [perpage] [page]
	restMux.HandlerFunc(http.MethodGet, "/rest/db/remoteneed", s.getDBRemoteNeed)             // device folder [perpage] [page]
	restMux.HandlerFunc(http.MethodGet, "/rest/db/localchanged", s.getDBLocalChanged)         // folder [perpage] [page]
	restMux.HandlerFunc(http.MethodGet, "/rest/db/status", s.getDBStatus)                     // folder
	restMux.HandlerFunc(http.MethodGet, "/rest/db/browse", s.getDBBrowse)                     // folder [prefix] [dirsonly] [levels]
	restMux.HandlerFunc(http.MethodGet, "/rest/folder/versions", s.getFolderVersions)         // folder
	restMux.HandlerFunc(http.MethodGet, "/rest/folder/errors", s.getFolderErrors)             // folder [perpage] [page]
	restMux.HandlerFunc(http.MethodGet, "/rest/folder/pullerrors", s.getFolderErrors)         // folder (deprecated)
	restMux.HandlerFunc(http.MethodGet, "/rest/events", s.getIndexEvents)                     // [since] [limit] [timeout] [events]
	restMux.HandlerFunc(http.MethodGet, "/rest/events/disk", s.getDiskEvents)                 // [since] [limit] [timeout]
	restMux.HandlerFunc(http.MethodGet, "/rest/noauth/health", s.getHealth)                   // -
	restMux.HandlerFunc(http.MethodGet, "/rest/stats/device", s.getDeviceStats)               // -
	restMux.HandlerFunc(http.MethodGet, "/rest/stats/folder", s.getFolderStats)               // -
	restMux.HandlerFunc(http.MethodGet, "/rest/svc/deviceid", s.getDeviceID)                  // id
	restMux.HandlerFunc(http.MethodGet, "/rest/svc/lang", s.getLang)                          // -
	restMux.HandlerFunc(http.MethodGet, "/rest/svc/report", s.getReport)                      // -
	restMux.HandlerFunc(http.MethodGet, "/rest/svc/random/string", s.getRandomString)         // [length]
	restMux.HandlerFunc(http.MethodGet, "/rest/system/browse", s.getSystemBrowse)             // current
	restMux.HandlerFunc(http.MethodGet, "/rest/system/connections", s.getSystemConnections)   // -
	restMux.HandlerFunc(http.MethodGet, "/rest/system/discovery", s.getSystemDiscovery)       // -
	restMux.HandlerFunc(http.MethodGet, "/rest/system/error", s.getSystemError)               // -
	restMux.HandlerFunc(http.MethodGet, "/rest/system/paths", s.getSystemPaths)               // -
	restMux.HandlerFunc(http.MethodGet, "/rest/system/ping", s.restPing)                      // -
	restMux.HandlerFunc(http.MethodGet, "/rest/system/status", s.getSystemStatus)             // -
	restMux.HandlerFunc(http.MethodGet, "/rest/system/upgrade", s.getSystemUpgrade)           // -
	restMux.HandlerFunc(http.MethodGet, "/rest/system/version", s.getSystemVersion)           // -
	restMux.HandlerFunc(http.MethodGet, "/rest/system/loglevels", s.getSystemDebug)           // -
	restMux.HandlerFunc(http.MethodGet, "/rest/system/log", s.getSystemLog)                   // [since]
	restMux.HandlerFunc(http.MethodGet, "/rest/system/log.txt", s.getSystemLogTxt)            // [since]

	// The POST handlers
	restMux.HandlerFunc(http.MethodPost, "/rest/db/prio", s.postDBPrio)                          // folder file
	restMux.HandlerFunc(http.MethodPost, "/rest/db/ignores", s.postDBIgnores)                    // folder
	restMux.HandlerFunc(http.MethodPost, "/rest/db/override", s.postDBOverride)                  // folder
	restMux.HandlerFunc(http.MethodPost, "/rest/db/revert", s.postDBRevert)                      // folder
	restMux.HandlerFunc(http.MethodPost, "/rest/db/scan", s.postDBScan)                          // folder [sub...] [delay]
	restMux.HandlerFunc(http.MethodPost, "/rest/folder/versions", s.postFolderVersionsRestore)   // folder <body>
	restMux.HandlerFunc(http.MethodPost, "/rest/system/error", s.postSystemError)                // <body>
	restMux.HandlerFunc(http.MethodPost, "/rest/system/error/clear", s.postSystemErrorClear)     // -
	restMux.HandlerFunc(http.MethodPost, "/rest/system/ping", s.restPing)                        // -
	restMux.HandlerFunc(http.MethodPost, "/rest/system/reset", s.postSystemReset)                // [folder]
	restMux.HandlerFunc(http.MethodPost, "/rest/system/restart", s.postSystemRestart)            // -
	restMux.HandlerFunc(http.MethodPost, "/rest/system/shutdown", s.postSystemShutdown)          // -
	restMux.HandlerFunc(http.MethodPost, "/rest/system/upgrade", s.postSystemUpgrade)            // -
	restMux.HandlerFunc(http.MethodPost, "/rest/system/pause", s.makeDevicePauseHandler(true))   // [device]
	restMux.HandlerFunc(http.MethodPost, "/rest/system/resume", s.makeDevicePauseHandler(false)) // [device]
	restMux.HandlerFunc(http.MethodPost, "/rest/system/loglevels", s.postSystemDebug)            // [enable] [disable]

	// The DELETE handlers
	restMux.HandlerFunc(http.MethodDelete, "/rest/cluster/pending/devices", s.deletePendingDevices) // device
	restMux.HandlerFunc(http.MethodDelete, "/rest/cluster/pending/folders", s.deletePendingFolders) // folder [device]

	// Config endpoints

	configBuilder := &configMuxBuilder{
		Router: restMux,
		id:     s.id,
		cfg:    s.cfg,
	}

	configBuilder.registerConfig("/rest/config")
	configBuilder.registerConfigInsync("/rest/config/insync") // deprecated
	configBuilder.registerConfigRequiresRestart("/rest/config/restart-required")
	configBuilder.registerFolders("/rest/config/folders")
	configBuilder.registerDevices("/rest/config/devices")
	configBuilder.registerFolder("/rest/config/folders/:id")
	configBuilder.registerDevice("/rest/config/devices/:id")
	configBuilder.registerDefaultFolder("/rest/config/defaults/folder")
	configBuilder.registerDefaultDevice("/rest/config/defaults/device")
	configBuilder.registerDefaultIgnores("/rest/config/defaults/ignores")
	configBuilder.registerOptions("/rest/config/options")
	configBuilder.registerLDAP("/rest/config/ldap")
	configBuilder.registerGUI("/rest/config/gui")

	// Deprecated config endpoints
	configBuilder.registerConfigDeprecated("/rest/system/config") // POST instead of PUT
	configBuilder.registerConfigInsync("/rest/system/config/insync")

	// Debug endpoints, not for general use
	debugMux := http.NewServeMux()
	debugMux.HandleFunc("/rest/debug/cpuprof", s.getCPUProf) // duration
	debugMux.HandleFunc("/rest/debug/heapprof", s.getHeapProf)
	debugMux.HandleFunc("/rest/debug/support", s.getSupportBundle)
	debugMux.HandleFunc("/rest/debug/file", s.getDebugFile)
	restMux.Handler(http.MethodGet, "/rest/debug/*method", debugMux)

	// A handler that disables caching
	noCacheRestMux := noCacheMiddleware(restMux)

	// The main routing handler
	mux := http.NewServeMux()
	mux.Handle("/rest/", noCacheRestMux)
	mux.HandleFunc("/qr/", s.getQR)

	// Serve compiled in assets unless an asset directory was set (for development)
	mux.Handle("/", s.statics)

	// Handle the special meta.js path
	mux.Handle("/meta.js", noCacheMiddleware(http.HandlerFunc(s.getJSMetadata)))

	// Handle Prometheus metrics
	promHttpHandler := promhttp.Handler()
	mux.Handle("/metrics", promHttpHandler)

	guiCfg := s.cfg.GUI()

	// Wrap everything in CSRF protection. The /rest prefix should be
	// protected, other requests will grant cookies.
	var handler http.Handler = newCsrfManager(s.id.Short().String(), "/rest", guiCfg, mux, s.miscDB)

	// Add our version and ID as a header to responses
	handler = withDetailsMiddleware(s.id, handler)

	// Wrap everything in basic auth, if user/password is set.
	if guiCfg.IsAuthEnabled() {
		tokenCookieManager := newTokenCookieManager(s.id.Short().String(), guiCfg, s.evLogger, s.miscDB)
		loginTokens := newTokenManager("logintokens", nil, 10*time.Second, 5)
		authMW := newBasicAuthAndSessionMiddleware(tokenCookieManager, loginTokens, guiCfg, s.cfg.LDAP(), handler, s.evLogger)
		handler = authMW

		restMux.Handler(http.MethodPost, "/rest/noauth/auth/password", http.HandlerFunc(authMW.passwordAuthHandler))

		// Logout is a no-op without a valid session cookie, so /noauth/ is fine here
		restMux.Handler(http.MethodPost, "/rest/noauth/auth/logout", http.HandlerFunc(authMW.handleLogout))

		restMux.Handler(http.MethodPost, "/rest/auth/logintoken", http.HandlerFunc(authMW.newLoginToken))
	}

	// Redirect to HTTPS if we are supposed to
	if guiCfg.UseTLS() {
		handler = redirectToHTTPSMiddleware(handler)
	}

	// Add the CORS handling
	handler = corsMiddleware(handler, guiCfg.InsecureAllowFrameLoading)

	if addressIsLocalhost(guiCfg.Address()) && !guiCfg.InsecureSkipHostCheck {
		// Verify source host
		handler = localhostMiddleware(handler)
	}

	handler = debugMiddleware(handler)

	srv := http.Server{
		Handler: handler,
		// ReadTimeout must be longer than SyncthingController $scope.refresh
		// interval to avoid HTTP keepalive/GUI refresh race.
		ReadTimeout: 15 * time.Second,
		// Prevent the HTTP server from logging stuff on its own. The things we
		// care about we log ourselves from the handlers.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	if shouldDebugHTTP() {
		srv.ErrorLog = log.Default()
	}

	slog.InfoContext(ctx, "GUI and API listening", slogutil.Address(listener.Addr()))
	slog.InfoContext(ctx, "Access the GUI via the following URL: "+guiCfg.URL()) //nolint:sloglint
	if s.started != nil {
		// only set when run by the tests
		select {
		case <-ctx.Done(): // Shouldn't return directly due to cleanup below
		case s.started <- listener.Addr().String():
		}
	}

	// Indicate successful initial startup, to ourselves and to interested
	// listeners (i.e. the thing that starts the browser).
	select {
	case <-s.startedOnce:
	default:
		close(s.startedOnce)
	}

	// Serve in the background

	serveError := make(chan error, 1)
	go func() {
		select {
		case serveError <- srv.Serve(listener):
		case <-ctx.Done():
		}
	}()

	// Wait for stop, restart or error signals

	err = nil
	select {
	case <-ctx.Done():
		// Shutting down permanently
		slog.DebugContext(ctx, "Shutting down (stop)")
	case <-s.configChanged:
		// Soft restart due to configuration change
		slog.DebugContext(ctx, "Restarting (config changed)")
	case err = <-s.exitChan:
	case err = <-serveError:
		// Restart due to listen/serve failure
		slog.ErrorContext(ctx, "GUI/API error (restarting)", slogutil.Error(err))
	}
	// Give it a moment to shut down gracefully, e.g. if we are restarting
	// due to a config change through the API, let that finish successfully.
	timeout, cancel := context.WithTimeout(context.Background(), s.shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(timeout); errors.Is(err, timeout.Err()) {
		srv.Close()
	}

	return err
}

// Complete implements suture.IsCompletable, which signifies to the supervisor
// whether to stop restarting the service.
func (s *service) Complete() bool {
	select {
	case <-s.startedOnce:
		return s.startupErr != nil
	default:
	}
	return false
}

func (s *service) String() string {
	return fmt.Sprintf("api.service@%p", s)
}

func (*service) VerifyConfiguration(_, to config.Configuration) error {
	if to.GUI.Network() != "tcp" {
		return nil
	}
	_, err := net.ResolveTCPAddr("tcp", to.GUI.Address())
	return err
}

func (s *service) CommitConfiguration(from, to config.Configuration) bool {
	if to.GUI == from.GUI {
		// No GUI changes, we're done here.
		return true
	}

	if to.GUI.Theme != from.GUI.Theme {
		s.statics.setTheme(to.GUI.Theme)
	}

	// Tell the serve loop to restart
	s.configChanged <- struct{}{}

	return true
}

func (s *service) fatal(err *svcutil.FatalErr) {
	// s.exitChan is 1-buffered and whoever is first gets handled.
	select {
	case s.exitChan <- err:
	default:
	}
}

func debugMiddleware(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t0 := time.Now()
		h.ServeHTTP(w, r)

		if shouldDebugHTTP() {
			ms := 1000 * time.Since(t0).Seconds()

			// The variable `w` is most likely a *http.response, which we can't do
			// much with since it's a non exported type. We can however peek into
			// it with reflection to get at the status code and number of bytes
			// written.
			var status, written int64
			if rw := reflect.Indirect(reflect.ValueOf(w)); rw.IsValid() && rw.Kind() == reflect.Struct {
				if rf := rw.FieldByName("status"); rf.IsValid() && rf.Kind() == reflect.Int {
					status = rf.Int()
				}
				if rf := rw.FieldByName("written"); rf.IsValid() && rf.Kind() == reflect.Int64 {
					written = rf.Int()
				}
			}
			l.Debugf("http: %s %q: status %d, %d bytes in %.02f ms", r.Method, r.URL.String(), status, written, ms)
		}
	})
}

func corsMiddleware(next http.Handler, allowFrameLoading bool) http.Handler {
	// Handle CORS headers and CORS OPTIONS request.
	// CORS OPTIONS request are typically sent by browser during AJAX preflight
	// when the browser initiate a POST request.
	//
	// As the OPTIONS request is unauthorized, this handler must be the first
	// of the chain (hence added at the end).
	//
	// See https://www.w3.org/TR/cors/ for details.
	//
	// The constant headers below are assigned as pre-allocated slices
	// instead of via Header().Set, which allocates per call. The slices
	// are created once, when the middleware is built, and shared by all
	// requests; they must never be mutated. The keys are the canonical
	// MIME header spellings, so a later Set on the same logical key
	// updates this entry instead of creating a duplicate.
	xFrameOptions := []string{"SAMEORIGIN"}
	xXSSProtection := []string{"1; mode=block"}
	xContentTypeOptions := []string{"nosniff"}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Process OPTIONS requests
		if r.Method == http.MethodOptions {
			// Add a generous access-control-allow-origin header for CORS requests
			w.Header().Add("Access-Control-Allow-Origin", "*")
			// Only GET/POST/OPTIONS Methods are supported
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			// Only these headers can be set
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-API-Key")
			// The request is meant to be cached 10 minutes
			w.Header().Set("Access-Control-Max-Age", "600")

			// Indicate that no content will be returned
			w.WriteHeader(http.StatusNoContent)

			return
		}

		// Other security related headers that should be present.
		// https://www.owasp.org/index.php/Security_Headers

		if !allowFrameLoading {
			// We don't want to be rendered in an <iframe>,
			// <frame> or <object>. (Unless we do it ourselves.
			// This is also an escape hatch for people who serve
			// Syncthing GUI as part of their own website
			// through a proxy, so they don't need to set the
			// allowFrameLoading bool.)
			w.Header()["X-Frame-Options"] = xFrameOptions
		}

		// If the browser senses an XSS attack it's allowed to take
		// action. (How this would not always be the default I
		// don't fully understand.)
		w.Header()["X-Xss-Protection"] = xXSSProtection

		// Our content type headers are correct. Don't guess.
		w.Header()["X-Content-Type-Options"] = xContentTypeOptions

		// For everything else, pass to the next handler
		next.ServeHTTP(w, r)
	})
}

func redirectToHTTPSMiddleware(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil {
			// Redirect HTTP requests to HTTPS
			r.URL.Host = r.Host
			r.URL.Scheme = "https"
			http.Redirect(w, r, r.URL.String(), http.StatusTemporaryRedirect)
		} else {
			h.ServeHTTP(w, r)
		}
	})
}

func noCacheMiddleware(h http.Handler) http.Handler {
	// See corsMiddleware: constant headers are pre-allocated slices
	// assigned directly, under canonical keys. Expires stays a Set:
	// its value is new per request.
	cacheControl := []string{"max-age=0, no-cache, no-store"}
	pragma := []string{"no-cache"}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header()["Cache-Control"] = cacheControl
		w.Header().Set("Expires", time.Now().UTC().Format(http.TimeFormat))
		w.Header()["Pragma"] = pragma
		h.ServeHTTP(w, r)
	})
}

func withDetailsMiddleware(id protocol.DeviceID, h http.Handler) http.Handler {
	idStr := id.String()
	// See corsMiddleware: constant headers are pre-allocated slices
	// assigned directly, under canonical keys.
	xSyncthingVersion := []string{build.Version}
	xSyncthingID := []string{idStr}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header()["X-Syncthing-Version"] = xSyncthingVersion
		w.Header()["X-Syncthing-Id"] = xSyncthingID
		h.ServeHTTP(w, r)
	})
}

func localhostMiddleware(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if addressIsLocalhost(r.Host) {
			h.ServeHTTP(w, r)
			return
		}

		http.Error(w, "Host check error", http.StatusForbidden)
	})
}

func (s *service) getPendingDevices(w http.ResponseWriter, _ *http.Request) {
	devices, err := s.model.PendingDevices()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sendJSON(w, devices)
}

func (s *service) deletePendingDevices(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()

	device := qs.Get("device")
	deviceID, err := protocol.DeviceIDFromString(device)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if err := s.model.DismissPendingDevice(deviceID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *service) getPendingFolders(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()

	device := qs.Get("device")
	deviceID, err := protocol.DeviceIDFromString(device)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	folders, err := s.model.PendingFolders(deviceID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sendJSON(w, folders)
}

func (s *service) deletePendingFolders(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()

	device := qs.Get("device")
	deviceID, err := protocol.DeviceIDFromString(device)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	folderID := qs.Get("folder")

	if err := s.model.DismissPendingFolder(deviceID, folderID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (*service) restPing(w http.ResponseWriter, _ *http.Request) {
	// Constant JSON body, byte-identical to the previous sendJSON
	// output ({"ping":"pong"} plus newline). Writing the []byte
	// literal does not allocate; sendJSON allocated a map, an encoder
	// and a buffer per call.
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("{\"ping\":\"pong\"}\n"))
}

func (*service) getSystemPaths(w http.ResponseWriter, _ *http.Request) {
	sendJSON(w, locations.ListExpandedPaths())
}

func (s *service) getJSMetadata(w http.ResponseWriter, _ *http.Request) {
	idStr := s.idStr
	if idStr == "" {
		// Service built without New (tests): fall back to computing it.
		idStr = s.id.String()
	}
	idShortStr := s.idShortStr
	if idShortStr == "" {
		// Service built without New (tests): fall back to computing it.
		idShortStr = s.id.Short().String()
	}
	meta, _ := json.Marshal(struct {
		Authenticated bool   `json:"authenticated"`
		DeviceID      string `json:"deviceID"`
		DeviceIDShort string `json:"deviceIDShort"`
	}{
		Authenticated: true,
		DeviceID:      idStr,
		DeviceIDShort: idShortStr,
	})
	w.Header().Set("Content-Type", "application/javascript")
	fmt.Fprintf(w, "var metadata = %s;\n", meta)
}

func (*service) getSystemVersion(w http.ResponseWriter, _ *http.Request) {
	// Anonymous struct (fields in alphabetical key order, as the map
	// encoder emitted them) instead of a map envelope: same JSON bytes,
	// no map building, key sorting or boxing through any.
	sendJSON(w, struct {
		Arch        string    `json:"arch"`
		Codename    string    `json:"codename"`
		Container   bool      `json:"container"`
		Date        time.Time `json:"date"`
		Extra       string    `json:"extra"`
		IsBeta      bool      `json:"isBeta"`
		IsCandidate bool      `json:"isCandidate"`
		IsRelease   bool      `json:"isRelease"`
		LongVersion string    `json:"longVersion"`
		Os          string    `json:"os"`
		Stamp       string    `json:"stamp"`
		Tags        []string  `json:"tags"`
		User        string    `json:"user"`
		Version     string    `json:"version"`
	}{
		Arch:        runtime.GOARCH,
		Codename:    build.Codename,
		Container:   incontainer.Detect(),
		Date:        build.Date,
		Extra:       build.Extra,
		IsBeta:      build.IsBeta,
		IsCandidate: build.IsCandidate,
		IsRelease:   build.IsRelease,
		LongVersion: build.LongVersion,
		Os:          runtime.GOOS,
		Stamp:       build.Stamp,
		Tags:        build.TagsList(),
		User:        build.User,
		Version:     build.Version,
	})
}

func (*service) getSystemDebug(w http.ResponseWriter, _ *http.Request) {
	sendJSON(w, struct {
		Levels   map[string]slog.Level `json:"levels"`
		Packages map[string]string     `json:"packages"`
	}{
		Levels:   slogutil.PackageLevels(),
		Packages: slogutil.PackageDescrs(),
	})
}

func (*service) postSystemDebug(w http.ResponseWriter, r *http.Request) {
	var levelRequest map[string]slog.Level
	if err := unmarshalTo(r.Body, &levelRequest); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Only packages that registered a description — the exact set
	// GET /rest/system/debug returns — may have their level changed.
	// Unknown keys would otherwise grow the level map without bound
	// (and spam one INFO line per key) while staying invisible in the
	// GET response. Ressalva: a package that registers lazily after
	// a POST has its level dropped until the next POST; that is narrow
	// and loses nothing permanently.
	pkgs := slogutil.PackageDescrs()
	for pkg, level := range levelRequest {
		if _, ok := pkgs[pkg]; ok {
			slogutil.SetPackageLevel(pkg, level)
		}
	}
}

func (s *service) getDBBrowse(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	folder := qs.Get("folder")
	prefix := qs.Get("prefix")
	dirsOnly := qs.Get("dirsonly") != ""

	levels, err := strconv.Atoi(qs.Get("levels"))
	if err != nil {
		levels = -1
	}
	result, err := s.model.GlobalDirectoryTree(folder, prefix, levels, dirsOnly)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	sendJSON(w, result)
}

func (s *service) getDBCompletion(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	folder := qs.Get("folder")    // empty means all folders
	deviceStr := qs.Get("device") // empty means local device ID

	// We will check completion status for either the local device, or a
	// specific given device ID.

	device := protocol.LocalDeviceID
	if deviceStr != "" {
		var err error
		device, err = protocol.DeviceIDFromString(deviceStr)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	if comp, err := s.model.Completion(device, folder); err != nil {
		status := http.StatusInternalServerError
		if isFolderNotFound(err) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
	} else {
		// Anonymous struct in place of comp.Map(): same JSON bytes
		// (fields in alphabetical key order, as the map encoder
		// emitted them; RemoteState.String() is what its MarshalText
		// renders), without building the map.
		sendJSON(w, struct {
			Completion  float64 `json:"completion"`
			GlobalBytes int64   `json:"globalBytes"`
			GlobalItems int     `json:"globalItems"`
			NeedBytes   int64   `json:"needBytes"`
			NeedDeletes int     `json:"needDeletes"`
			NeedItems   int     `json:"needItems"`
			RemoteState string  `json:"remoteState"`
			Sequence    int64   `json:"sequence"`
		}{
			Completion:  comp.CompletionPct,
			GlobalBytes: comp.GlobalBytes,
			GlobalItems: comp.GlobalItems,
			NeedBytes:   comp.NeedBytes,
			NeedDeletes: comp.NeedDeletes,
			NeedItems:   comp.NeedItems,
			RemoteState: comp.RemoteState.String(),
			Sequence:    comp.Sequence,
		})
	}
}

func (s *service) getDBStatus(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	folder := qs.Get("folder")
	if sum, err := s.fss.Summary(folder); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
	} else {
		sendJSON(w, sum)
	}
}

func (s *service) postDBOverride(_ http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	folder := qs.Get("folder")
	go s.model.Override(folder)
}

func (s *service) postDBRevert(_ http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	folder := qs.Get("folder")
	go s.model.Revert(folder)
}

func getPagingParams(qs url.Values) (int, int) {
	// Cap page and perpage at 1<<31-1 so each value stays in range of
	// int on 32-bit builds, and cap page further so that
	// (page-1)*perpage, as computed by getFolderErrors and by the
	// model (newPager, Jobs), stays within int32 too: the per-value
	// cap alone does not bound the product -- with page == perpage ==
	// 1<<31-1 it wraps to a negative int32, which getFolderErrors and
	// Jobs then use as a slice index (panic) and newPager as toSkip
	// (silently drops everything). The default perpage (1<<16) and
	// all small values are unchanged.
	const maxPagingParam = 1<<31 - 1
	page, err := strconv.Atoi(qs.Get("page"))
	if err != nil || page < 1 {
		page = 1
	} else if page > maxPagingParam {
		page = maxPagingParam
	}
	perpage, err := strconv.Atoi(qs.Get("perpage"))
	if err != nil || perpage < 1 {
		perpage = 1 << 16
	} else if perpage > maxPagingParam {
		perpage = maxPagingParam
	}
	// Cap page further, in int64 arithmetic, so that
	// (page-1)*perpage stays within int32: with page == perpage ==
	// 1<<31-1 the product wraps to a negative int32, which
	// getFolderErrors and Jobs then use as a slice index (panic)
	// and newPager as toSkip (silently drops everything). The
	// int64 is load-bearing: maxPagingParam/perpage + 1 overflows
	// int32 when perpage == 1 (2^31), which would cap every page
	// down to a negative number on 32-bit builds.
	//
	// maxPage itself is capped at maxPagingParam first: with
	// perpage == 1, maxPage is 2^31, and int(2^31) wraps to a
	// negative number on 32-bit builds, which would be echoed as
	// a negative page in the JSON response. (Unreachable with the
	// per-value cap above, which already bounds page to
	// maxPagingParam, but the invariant must not depend on it.)
	maxPage := int64(maxPagingParam)/int64(perpage) + 1
	if maxPage > maxPagingParam {
		maxPage = maxPagingParam
	}
	if int64(page) > maxPage {
		page = int(maxPage)
	}
	return page, perpage
}

func (s *service) getDBNeed(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()

	folder := qs.Get("folder")

	page, perpage := getPagingParams(qs)

	progress, queued, rest, err := s.model.NeedFolderFiles(folder, page, perpage)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	// Convert the struct to a more loose structure, and inject the size.
	sendJSON(w, struct {
		Page     int            `json:"page"`
		Perpage  int            `json:"perpage"`
		Progress []jsonFileInfo `json:"progress"`
		Queued   []jsonFileInfo `json:"queued"`
		Rest     []jsonFileInfo `json:"rest"`
	}{
		Page:     page,
		Perpage:  perpage,
		Progress: toJsonFileInfoSlice(progress),
		Queued:   toJsonFileInfoSlice(queued),
		Rest:     toJsonFileInfoSlice(rest),
	})
}

func (s *service) getDBRemoteNeed(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()

	folder := qs.Get("folder")
	device := qs.Get("device")
	deviceID, err := protocol.DeviceIDFromString(device)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	page, perpage := getPagingParams(qs)

	files, err := s.model.RemoteNeedFolderFiles(folder, deviceID, page, perpage)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	sendJSON(w, struct {
		Files   []jsonFileInfo `json:"files"`
		Page    int            `json:"page"`
		Perpage int            `json:"perpage"`
	}{
		Files:   toJsonFileInfoSlice(files),
		Page:    page,
		Perpage: perpage,
	})
}

func (s *service) getDBLocalChanged(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()

	folder := qs.Get("folder")

	page, perpage := getPagingParams(qs)

	files, err := s.model.LocalChangedFolderFiles(folder, page, perpage)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	sendJSON(w, struct {
		Files   []jsonFileInfo `json:"files"`
		Page    int            `json:"page"`
		Perpage int            `json:"perpage"`
	}{
		Files:   toJsonFileInfoSlice(files),
		Page:    page,
		Perpage: perpage,
	})
}

func (s *service) getSystemConnections(w http.ResponseWriter, _ *http.Request) {
	sendJSON(w, s.model.ConnectionStats())
}

func (s *service) getDeviceStats(w http.ResponseWriter, _ *http.Request) {
	stats, err := s.model.DeviceStatistics()
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	sendJSON(w, stats)
}

func (s *service) getFolderStats(w http.ResponseWriter, _ *http.Request) {
	stats, err := s.model.FolderStatistics()
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	sendJSON(w, stats)
}

func (s *service) getDBFile(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	folder := qs.Get("folder")
	file := qs.Get("file")

	errStatus := http.StatusInternalServerError
	gf, gfOk, err := s.model.CurrentGlobalFile(folder, file)
	if err != nil {
		if isFolderNotFound(err) {
			errStatus = http.StatusNotFound
		}
		http.Error(w, err.Error(), errStatus)
		return
	}

	lf, lfOk, err := s.model.CurrentFolderFile(folder, file)
	if err != nil {
		if isFolderNotFound(err) {
			errStatus = http.StatusNotFound
		}
		http.Error(w, err.Error(), errStatus)
		return
	}

	if !(gfOk || lfOk) {
		// This file for sure does not exist.
		http.Error(w, "No such object in the index", http.StatusNotFound)
		return
	}

	av, err := s.model.Availability(folder, gf, protocol.BlockInfo{})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	sendJSON(w, struct {
		Availability []model.Availability `json:"availability"`
		Global       jsonFileInfo         `json:"global"`
		Local        jsonFileInfo         `json:"local"`
	}{
		Availability: av,
		Global:       jsonFileInfo(gf),
		Local:        jsonFileInfo(lf),
	})
}

func (s *service) getDebugFile(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	folder := qs.Get("folder")
	file := qs.Get("file")

	lf, _, _ := s.model.CurrentFolderFile(folder, file)
	gf, _, _ := s.model.CurrentGlobalFile(folder, file)
	av, _ := s.model.Availability(folder, protocol.FileInfo{Name: file}, protocol.BlockInfo{})

	sendJSON(w, struct {
		Availability []model.Availability `json:"availability"`
		Global       jsonFileInfo         `json:"global"`
		Local        jsonFileInfo         `json:"local"`
	}{
		Availability: av,
		Global:       jsonFileInfo(gf),
		Local:        jsonFileInfo(lf),
	})
}

func (s *service) postSystemRestart(w http.ResponseWriter, _ *http.Request) {
	s.flushResponse(`{"ok": "restarting"}`, w)

	s.fatal(&svcutil.FatalErr{
		Err:    errors.New("restart initiated by rest API"),
		Status: svcutil.ExitRestart,
	})
}

func (s *service) postSystemReset(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	folder := qs.Get("folder")

	if len(folder) > 0 {
		// Folder() looks a single folder up instead of Folders()
		// deep-copying the whole map.
		if _, ok := s.cfg.Folder(folder); !ok {
			http.Error(w, "Invalid folder ID", http.StatusInternalServerError)
			return
		}
	}

	if folder == "" {
		// Reset all folders.
		for folder := range s.cfg.Folders() {
			if err := s.model.ResetFolder(folder); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		s.flushResponse(`{"ok": "resetting database"}`, w)
	} else {
		// Reset a specific folder, assuming it's supposed to exist.
		if err := s.model.ResetFolder(folder); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.flushResponse(`{"ok": "resetting folder `+folder+`"}`, w)
	}

	s.fatal(&svcutil.FatalErr{
		Err:    errors.New("restart after db reset initiated by rest API"),
		Status: svcutil.ExitRestart,
	})
}

func (s *service) postSystemShutdown(w http.ResponseWriter, _ *http.Request) {
	s.flushResponse(`{"ok": "shutting down"}`, w)
	s.fatal(&svcutil.FatalErr{
		Err:    errors.New("shutdown initiated by rest API"),
		Status: svcutil.ExitSuccess,
	})
}

func (*service) flushResponse(resp string, w http.ResponseWriter) {
	w.Write([]byte(resp + "\n"))
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *service) getSystemStatus(w http.ResponseWriter, _ *http.Request) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	tilde, _ := fs.ExpandTilde("~")
	myID := s.idStr
	if myID == "" {
		// Service built without New (tests): fall back to computing it.
		myID = s.id.String()
	}
	opts := s.cfg.Options()
	guiAddr := s.listenerAddrStr
	if guiAddr == "" {
		// Service built without Serve (tests): fall back to computing it.
		guiAddr = s.listenerAddr.String()
	}
	// Anonymous struct instead of a map: the encoder emits struct
	// fields in declaration order, so the fields are declared in the
	// alphabetical order of the keys to keep the output byte-identical
	// to the map form. The four discovery keys only exist when
	// announcement is enabled, so they are pointers: nil (omitted)
	// when disabled, non-nil (emitted even when the map is empty)
	// when enabled.
	res := struct {
		Alloc                   uint64                                       `json:"alloc"`
		ConnectionServiceStatus map[string]connections.ListenerStatusEntry   `json:"connectionServiceStatus"`
		CPUPercent              int                                          `json:"cpuPercent"`
		DiscoveryEnabled        *bool                                        `json:"discoveryEnabled,omitempty"`
		DiscoveryErrors         *map[string]*string                          `json:"discoveryErrors,omitempty"`
		DiscoveryMethods        *int                                         `json:"discoveryMethods,omitempty"`
		DiscoveryStatus         *map[string]discoveryStatusEntry             `json:"discoveryStatus,omitempty"`
		Goroutines              int                                          `json:"goroutines"`
		GUIAddressOverridden    bool                                         `json:"guiAddressOverridden"`
		GUIAddressUsed          string                                       `json:"guiAddressUsed"`
		LastDialStatus          map[string]connections.ConnectionStatusEntry `json:"lastDialStatus"`
		MyID                    string                                       `json:"myID"`
		PathSeparator           string                                       `json:"pathSeparator"`
		StartTime               time.Time                                    `json:"startTime"`
		Sys                     uint64                                       `json:"sys"`
		Tilde                   string                                       `json:"tilde"`
		Uptime                  int                                          `json:"uptime"`
		URVersionMax            int                                          `json:"urVersionMax"`
	}{
		Alloc:                   m.Alloc,
		ConnectionServiceStatus: s.connectionsService.ListenerStatus(),
		CPUPercent:              0, // deprecated from API
		Goroutines:              runtime.NumGoroutine(),
		GUIAddressOverridden:    s.cfg.GUI().IsOverridden(),
		GUIAddressUsed:          guiAddr,
		LastDialStatus:          s.connectionsService.ConnectionStatus(),
		MyID:                    myID,
		PathSeparator:           string(filepath.Separator),
		StartTime:               ur.StartTime,
		Sys:                     m.Sys - m.HeapReleased,
		Tilde:                   tilde,
		Uptime:                  s.urService.UptimeS(),
		URVersionMax:            ur.Version,
	}
	if opts.LocalAnnEnabled || opts.GlobalAnnEnabled {
		enabled := true
		discoStatus := s.discoverer.ChildErrors()
		discoErrors := make(map[string]*string, len(discoStatus))
		for s, e := range discoStatus {
			if e != nil {
				discoErrors[s] = errorString(e)
			}
		}
		methods := len(discoStatus) // DEPRECATED: Redundant, only for backwards compatibility, should be removed.
		status := discoveryStatusMap(discoStatus)
		res.DiscoveryEnabled = &enabled
		res.DiscoveryErrors = &discoErrors
		res.DiscoveryMethods = &methods
		res.DiscoveryStatus = &status
	}

	sendJSON(w, res)
}

func (s *service) getSystemError(w http.ResponseWriter, _ *http.Request) {
	sendJSON(w, struct {
		Errors []slogutil.Line `json:"errors"`
	}{
		Errors: s.guiErrors.Since(time.Time{}),
	})
}

func (*service) postSystemError(_ http.ResponseWriter, r *http.Request) {
	// Bounded read: the error report is logged, so truncating an
	// oversized body is harmless, but the allocation must stay bounded.
	bs, _ := io.ReadAll(io.LimitReader(r.Body, maxRequestBodySize))
	r.Body.Close()
	slog.Error("External error report", slogutil.Error(string(bs)))
}

func (s *service) postSystemErrorClear(_ http.ResponseWriter, _ *http.Request) {
	s.guiErrors.Clear()
}

func (s *service) getSystemLog(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	since, err := time.Parse(time.RFC3339, q.Get("since"))
	if err != nil {
		l.Debugln(err)
	}
	sendJSON(w, struct {
		Messages []slogutil.Line `json:"messages"`
	}{
		Messages: s.systemLog.Since(since),
	})
}

func (s *service) getSystemLogTxt(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	since, err := time.Parse(time.RFC3339, q.Get("since"))
	if err != nil {
		l.Debugln(err)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")

	// AppendFormat into a reused buffer: same bytes as Format +
	// Fprintf, without the per-line string and formatting allocs.
	// The buffer must be reused across lines: a make per line costs
	// more than the Fprintf it replaces.
	var buf [128]byte
	for _, line := range s.systemLog.Since(since) {
		out := line.When.AppendFormat(buf[:0], time.RFC3339)
		out = append(out, ": "...)
		out = append(out, line.Message...)
		out = append(out, '\n')
		w.Write(out)
	}
}

type fileEntry struct {
	name string
	data []byte
}

func (s *service) getSupportBundle(w http.ResponseWriter, r *http.Request) {
	var files []fileEntry
	const profilingDuration = 4 * time.Second

	// Redacted configuration as a JSON
	if jsonConfig, err := json.MarshalIndent(getRedactedConfig(s), "", "  "); err != nil {
		slog.Warn("Failed to create config.json in support bundle", slogutil.Error(err))
	} else {
		files = append(files, fileEntry{name: "config.json.txt", data: jsonConfig})
	}

	// Log as a text
	var buflog bytes.Buffer
	var lineBuf [128]byte
	for _, line := range s.systemLog.Since(time.Time{}) {
		out := line.When.AppendFormat(lineBuf[:0], time.RFC3339)
		out = append(out, ": "...)
		out = append(out, line.Message...)
		out = append(out, '\n')
		buflog.Write(out)
	}
	files = append(files, fileEntry{name: "log-inmemory.txt", data: buflog.Bytes()})

	// Errors as a JSON
	if errs := s.guiErrors.Since(time.Time{}); len(errs) > 0 {
		if jsonError, err := json.MarshalIndent(errs, "", "  "); err != nil {
			slog.Warn("Failed to create errors.json in support bundle", slogutil.Error(err))
		} else {
			files = append(files, fileEntry{name: "errors.json.txt", data: jsonError})
		}
	}

	// Panic files
	if panicFiles, err := filepath.Glob(filepath.Join(locations.GetBaseDir(locations.ConfigBaseDir), "panic*")); err == nil {
		for _, f := range panicFiles {
			if panicFile, err := os.ReadFile(f); err != nil {
				slog.Warn("Failed to load panic file for support bundle", slogutil.FilePath(filepath.Base(f)), slogutil.Error(err))
			} else {
				files = append(files, fileEntry{name: filepath.Base(f), data: panicFile})
			}
		}
	}

	// Archived log (default on Windows)
	if logFile, err := os.ReadFile(locations.Get(locations.LogFile)); err == nil {
		files = append(files, fileEntry{name: "log-ondisk.txt", data: logFile})
	}

	// Version and platform information as a JSON
	if versionPlatform, err := json.MarshalIndent(map[string]string{
		"now":         time.Now().Format(time.RFC3339),
		"version":     build.Version,
		"codename":    build.Codename,
		"longVersion": build.LongVersion,
		"os":          runtime.GOOS,
		"arch":        runtime.GOARCH,
	}, "", "  "); err == nil {
		files = append(files, fileEntry{name: "version-platform.json.txt", data: versionPlatform})
	} else {
		slog.Warn("Failed to create versionPlatform.json in support bundle", slogutil.Error(err))
	}

	// Report Data as a JSON
	if r, err := s.urService.ReportDataPreview(r.Context(), ur.Version); err != nil {
		slog.Warn("Failed to create usage-reporting.json.txt in support bundle", slogutil.Error(err))
	} else {
		if usageReportingData, err := json.MarshalIndent(r, "", "  "); err != nil {
			slog.Warn("Failed to serialize usage-reporting.json.txt in support bundle", slogutil.Error(err))
		} else {
			files = append(files, fileEntry{name: "usage-reporting.json.txt", data: usageReportingData})
		}
	}

	// Metrics data as text
	files = append(files, fileEntry{name: "metrics.txt", data: prometheusMetrics()})

	// Connection data as JSON
	connStats := s.model.ConnectionStats()
	if connStatsJSON, err := json.MarshalIndent(connStats, "", "  "); err != nil {
		slog.Warn("Failed to serialize connection-stats.json.txt in support bundle", slogutil.Error(err))
	} else {
		files = append(files, fileEntry{name: "connection-stats.json.txt", data: connStatsJSON})
	}

	// Write a goroutine profile
	if p := pprof.Lookup("goroutine"); p != nil {
		var goroutineBuf bytes.Buffer
		_ = p.WriteTo(&goroutineBuf, 0)
		filename := fmt.Sprintf("syncthing-goroutines-%s-%s-%s-%s.pprof", runtime.GOOS, runtime.GOARCH, build.Version, time.Now().Format("150405")) // hhmmss
		files = append(files, fileEntry{name: filename, data: goroutineBuf.Bytes()})
	}

	// Take a heap profile
	var heapBuf bytes.Buffer
	runtime.GC()
	if err := pprof.WriteHeapProfile(&heapBuf); err == nil {
		filename := fmt.Sprintf("syncthing-heap-%s-%s-%s-%s.pprof", runtime.GOOS, runtime.GOARCH, build.Version, time.Now().Format("150405")) // hhmmss
		files = append(files, fileEntry{name: filename, data: heapBuf.Bytes()})
	}

	// Enable block profiling
	runtime.SetBlockProfileRate(1)
	defer runtime.SetBlockProfileRate(0)

	// Take a CPU profile, waiting for the profiling duration. This also
	// gives time for the block profile.
	var cpuBuf bytes.Buffer
	if err := pprof.StartCPUProfile(&cpuBuf); err == nil {
		time.Sleep(profilingDuration)
		pprof.StopCPUProfile()
		filename := fmt.Sprintf("syncthing-cpu-%s-%s-%s-%s.pprof", runtime.GOOS, runtime.GOARCH, build.Version, time.Now().Format("150405")) // hhmmss
		files = append(files, fileEntry{name: filename, data: cpuBuf.Bytes()})
	}

	// Write the block profile
	if p := pprof.Lookup("block"); p != nil {
		var blockBuf bytes.Buffer
		_ = p.WriteTo(&blockBuf, 0)
		filename := fmt.Sprintf("syncthing-block-%s-%s-%s-%s.pprof", runtime.GOOS, runtime.GOARCH, build.Version, time.Now().Format("150405")) // hhmmss
		files = append(files, fileEntry{name: filename, data: blockBuf.Bytes()})
	}

	// Add buffer files to buffer zip
	var zipFilesBuffer bytes.Buffer
	if err := writeZip(&zipFilesBuffer, files); err != nil {
		slog.Warn("Failed to create support bundle zip (buffer)", slogutil.Error(err))
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Set zip file name and path
	zipFileName := fmt.Sprintf("support-bundle-%s-%s.zip", s.id.Short().String(), time.Now().Format("2006-01-02T150405"))
	zipFilePath := filepath.Join(locations.GetBaseDir(locations.ConfigBaseDir), zipFileName)

	// Write buffer zip to local zip file (back up)
	if err := os.WriteFile(zipFilePath, zipFilesBuffer.Bytes(), 0o666); err != nil {
		slog.Warn("Failed to create support bundle zip (file)", slogutil.FilePath(zipFilePath), slogutil.Error(err))
	}

	// Serve the buffer zip to client for download
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename="+zipFileName)
	io.Copy(w, &zipFilesBuffer)
}

func prometheusMetrics() []byte {
	var metricsBuf bytes.Buffer
	wr := bufferedResponseWriter{Writer: &metricsBuf}
	promhttp.Handler().ServeHTTP(wr, &http.Request{
		Method: http.MethodGet,
		URL:    &url.URL{Scheme: "http://", Host: "localhost", Path: "/metrics"},
	})
	return metricsBuf.Bytes()
}

func (s *service) getSystemDiscovery(w http.ResponseWriter, _ *http.Request) {
	devices := make(map[string]discover.CacheEntry)

	if s.discoverer != nil {
		// Device ids can't be marshalled as keys so we need to manually
		// rebuild this map using strings. Discoverer may be nil if discovery
		// has not started yet. The string form of a device ID never
		// changes, so it is cached; entries for removed devices stay in
		// the map (~56 B each, bounded by the number of devices ever
		// seen). The handlers run concurrently, so the cache is guarded
		// by a mutex.
		s.deviceIDStrsMut.Lock()
		if s.deviceIDStrs == nil {
			s.deviceIDStrs = make(map[protocol.DeviceID]string)
		}
		for device, entry := range s.discoverer.Cache() {
			str, ok := s.deviceIDStrs[device]
			if !ok {
				str = device.String()
				s.deviceIDStrs[device] = str
			}
			devices[str] = entry
		}
		s.deviceIDStrsMut.Unlock()
	}

	sendJSON(w, devices)
}

func (s *service) getReport(w http.ResponseWriter, r *http.Request) {
	version := ur.Version
	if val, _ := strconv.Atoi(r.URL.Query().Get("version")); val > 0 {
		version = val
	}
	if r, err := s.urService.ReportDataPreview(context.TODO(), version); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	} else {
		sendJSON(w, r)
	}
}

func (*service) getRandomString(w http.ResponseWriter, r *http.Request) {
	length := 32
	if val, _ := strconv.Atoi(r.URL.Query().Get("length")); val > 0 {
		length = min(val, maxRandomStringLength)
	}
	str := rand.String(length)

	sendJSON(w, struct {
		Random string `json:"random"`
	}{
		Random: str,
	})
}

func (s *service) getDBIgnores(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()

	folder := qs.Get("folder")

	lines, patterns, err := s.model.LoadIgnores(folder)
	sendJSON(w, struct {
		Error    *string  `json:"error"`
		Expanded []string `json:"expanded"`
		Ignore   []string `json:"ignore"`
	}{
		Error:    errorString(err),
		Expanded: patterns,
		Ignore:   lines,
	})
}

func (s *service) postDBIgnores(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()

	bs, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodySize+1))
	r.Body.Close()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(bs) > maxRequestBodySize {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}

	var data map[string][]string
	err = json.Unmarshal(bs, &data)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	err = s.model.SetIgnores(qs.Get("folder"), data["ignore"])
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	s.getDBIgnores(w, r)
}

func (s *service) getIndexEvents(w http.ResponseWriter, r *http.Request) {
	// FormValue shares the single ParseForm of the query between
	// this handler and getEvents below (URL.Query() re-parses on
	// every call). GET-only route, so ParseForm touches just the
	// query, never the body.
	mask := s.getEventMask(r.FormValue("events"))
	sub := s.getEventSub(mask)
	s.getEvents(w, r, sub)
}

func (s *service) getDiskEvents(w http.ResponseWriter, r *http.Request) {
	sub := s.getEventSub(DiskEventMask)
	s.getEvents(w, r, sub)
}

func (*service) getEvents(w http.ResponseWriter, r *http.Request, eventSub events.BufferedSubscription) {
	// FormValue reuses the ParseForm already done by getIndexEvents
	// (a second ParseForm is a no-op once r.Form is set).
	sinceStr := r.FormValue("since")
	limitStr := r.FormValue("limit")
	timeoutStr := r.FormValue("timeout")
	since, _ := strconv.Atoi(sinceStr)
	limit, _ := strconv.Atoi(limitStr)

	timeout := defaultEventTimeout
	if timeoutSec, timeoutErr := strconv.Atoi(timeoutStr); timeoutErr == nil && timeoutSec >= 0 { // 0 is a valid timeout
		timeout = time.Duration(timeoutSec) * time.Second
	}
	timeout = min(timeout, 10*time.Minute)

	// Flush before blocking, to indicate that we've received the request and
	// that it should not be retried. Must set Content-Type header before
	// flushing.
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}

	// If there are no events available return an empty slice, as this gets serialized as `[]`
	evs := eventSub.Since(since, []events.Event{}, timeout)
	if 0 < limit && limit < len(evs) {
		evs = evs[len(evs)-limit:]
	}

	sendJSON(w, evs)
}

func (*service) getEventMask(evs string) events.EventType {
	eventMask := DefaultEventMask
	if evs != "" {
		eventMask = 0
		// Manual loop with strings.Cut instead of strings.Split: same
		// semantics (including empty segments and the trailing empty
		// segment of a trailing comma), but no []string allocation --
		// a ~1 MB ?events= value would otherwise allocate ~8 MB.
		for {
			ev, rest, found := strings.Cut(evs, ",")
			eventMask |= events.UnmarshalEventType(strings.TrimSpace(ev))
			if !found {
				break
			}
			evs = rest
		}
	}
	return eventMask
}

func (s *service) getEventSub(mask events.EventType) events.BufferedSubscription {
	s.eventSubsMut.Lock()
	defer s.eventSubsMut.Unlock()

	if s.eventSubsRaw == nil {
		// Service built without New (tests); the seeded default/disk
		// subscriptions have no raw subscription to unsubscribe.
		s.eventSubs = make(map[events.EventType]events.BufferedSubscription)
		s.eventSubsRaw = make(map[events.EventType]events.Subscription)
		s.eventSubsLastUsed = make(map[events.EventType]time.Time)
	}

	// Reclaim ad-hoc subscriptions idle for longer than
	// eventSubIdleTimeout. Each distinct mask used to hold a logger
	// subscription, a polling goroutine and a 1000-event ring forever.
	// The default and disk masks are never reclaimed (see const block).
	now := time.Now()
	for m, lastUsed := range s.eventSubsLastUsed {
		if m != DefaultEventMask && m != DiskEventMask && now.Sub(lastUsed) > eventSubIdleTimeout {
			if raw, ok := s.eventSubsRaw[m]; ok {
				raw.Unsubscribe()
			}
			delete(s.eventSubs, m)
			delete(s.eventSubsRaw, m)
			delete(s.eventSubsLastUsed, m)
		}
	}

	bufsub, ok := s.eventSubs[mask]
	if !ok {
		// Bound the number of live ad-hoc subscriptions: evict the
		// least recently used one before creating another, so a client
		// varying the mask cannot grow the set without limit.
		if mask != DefaultEventMask && mask != DiskEventMask && len(s.eventSubs) >= maxEventSubs+2 {
			var lruMask events.EventType
			var lruTime time.Time
			for m, lastUsed := range s.eventSubsLastUsed {
				if m == DefaultEventMask || m == DiskEventMask {
					continue
				}
				if lruTime.IsZero() || lastUsed.Before(lruTime) {
					lruMask, lruTime = m, lastUsed
				}
			}
			if !lruTime.IsZero() {
				if raw, ok := s.eventSubsRaw[lruMask]; ok {
					raw.Unsubscribe()
				}
				delete(s.eventSubs, lruMask)
				delete(s.eventSubsRaw, lruMask)
				delete(s.eventSubsLastUsed, lruMask)
			}
		}
		evsub := s.evLogger.Subscribe(mask)
		bufsub = events.NewBufferedSubscription(evsub, EventSubBufferSize)
		s.eventSubs[mask] = bufsub
		s.eventSubsRaw[mask] = evsub
	}
	s.eventSubsLastUsed[mask] = now

	return bufsub
}

func (s *service) getSystemUpgrade(w http.ResponseWriter, _ *http.Request) {
	if s.noUpgrade {
		http.Error(w, upgrade.ErrUpgradeUnsupported.Error(), http.StatusNotImplemented)
		return
	}
	opts := s.cfg.Options()
	rel, err := upgrade.LatestRelease(opts.ReleasesURL, build.Version, opts.UpgradeToPreReleases)
	if err != nil {
		httpError(w, err)
		return
	}
	cmp := upgrade.CompareVersions(rel.Tag, build.Version)
	sendJSON(w, struct {
		Latest     string `json:"latest"`
		MajorNewer bool   `json:"majorNewer"`
		Newer      bool   `json:"newer"`
		Running    string `json:"running"`
	}{
		Latest:     rel.Tag,
		MajorNewer: cmp == upgrade.MajorNewer,
		Newer:      cmp == upgrade.Newer,
		Running:    build.Version,
	})
}

func (*service) getDeviceID(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	idStr := qs.Get("id")
	id, err := protocol.DeviceIDFromString(idStr)

	if err == nil {
		sendJSON(w, struct {
			ID string `json:"id"`
		}{
			ID: id.String(),
		})
	} else {
		sendJSON(w, struct {
			Error string `json:"error"`
		}{
			Error: err.Error(),
		})
	}
}

func (*service) getLang(w http.ResponseWriter, r *http.Request) {
	lang := r.Header.Get("Accept-Language")
	weights := make(map[string]float64)
	n := 0
	for l := range strings.SplitSeq(lang, ",") {
		// Cap the number of entries: the header is bounded by
		// MaxHeaderBytes (1 MiB), and a pathological header with
		// ~60k codes would otherwise amplify into ~9.5 MB of
		// transient map entries. Real headers carry < 10 codes.
		if n >= 64 {
			break
		}
		n++
		code, rest, _ := strings.Cut(l, ";")
		code = strings.ToLower(strings.TrimSpace(code))
		weights[code] = 1.0
		if rest == "" {
			continue
		}
		weight := strings.ToLower(strings.TrimSpace(rest))
		if !strings.HasPrefix(weight, "q=") {
			continue
		}
		if q, err := strconv.ParseFloat(weight[2:], 32); err != nil {
			// Completely dismiss entries with invalid weight
			delete(weights, code)
		} else {
			weights[code] = q
		}
	}
	langs := make([]string, 0, len(weights))
	for code := range weights {
		langs = append(langs, code)
	}
	// Reorder by descending q value
	slices.SortStableFunc(langs, func(i, j string) int {
		return cmp.Compare(weights[j], weights[i])
	})
	sendJSON(w, langs)
}

func (s *service) postSystemUpgrade(w http.ResponseWriter, _ *http.Request) {
	opts := s.cfg.Options()
	rel, err := upgrade.LatestRelease(opts.ReleasesURL, build.Version, opts.UpgradeToPreReleases)
	if err != nil {
		httpError(w, err)
		return
	}

	if upgrade.CompareVersions(rel.Tag, build.Version) > upgrade.Equal {
		err = upgrade.To(rel)
		if err != nil {
			slog.Error("Failed to upgrade", slogutil.Error(err))
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		s.flushResponse(`{"ok": "restarting"}`, w)
		s.fatal(&svcutil.FatalErr{
			Err:    errors.New("exit after upgrade initiated by rest API"),
			Status: svcutil.ExitUpgrade,
		})
	}
}

func (s *service) makeDevicePauseHandler(paused bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		qs := r.URL.Query()
		deviceStr := qs.Get("device")

		var msg string
		var status int
		_, err := s.cfg.Modify(func(cfg *config.Configuration) {
			if deviceStr == "" {
				for i := range cfg.Devices {
					cfg.Devices[i].Paused = paused
				}
				return
			}

			device, err := protocol.DeviceIDFromString(deviceStr)
			if err != nil {
				msg = err.Error()
				status = 500
				return
			}

			_, i, ok := cfg.Device(device)
			if !ok {
				msg = "not found"
				status = http.StatusNotFound
				return
			}

			cfg.Devices[i].Paused = paused
		})

		if msg != "" {
			http.Error(w, msg, status)
		} else if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}
}

func (s *service) postDBScan(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	folder := qs.Get("folder")
	if folder != "" {
		subs := qs["sub"]
		err := s.model.ScanFolderSubdirs(folder, subs)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		nextStr := qs.Get("next")
		next, err := strconv.Atoi(nextStr)
		if err == nil {
			s.model.DelayScan(folder, time.Duration(next)*time.Second)
		}
	} else {
		errors := s.model.ScanFolders()
		if len(errors) > 0 {
			http.Error(w, "Error scanning folders", http.StatusInternalServerError)
			sendJSON(w, errors)
			return
		}
	}
}

func (s *service) postDBPrio(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	folder := qs.Get("folder")
	file := qs.Get("file")
	s.model.BringToFront(folder, file)
	s.getDBNeed(w, r)
}

func (*service) getHealth(w http.ResponseWriter, _ *http.Request) {
	// Constant JSON body, byte-identical to the previous sendJSON
	// output ({"status":"OK"} plus newline). See restPing.
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("{\"status\":\"OK\"}\n"))
}

func (*service) getQR(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	text := qs.Get("text")
	code, err := qr.Encode(text, qr.M)
	if err != nil {
		http.Error(w, "Invalid", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "image/png")
	w.Write(code.PNG())
}

func (s *service) getFolderVersions(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	versions, err := s.model.GetFolderVersions(qs.Get("folder"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sendJSON(w, versions)
}

func (s *service) postFolderVersionsRestore(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()

	bs, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodySize+1))
	r.Body.Close()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(bs) > maxRequestBodySize {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}

	var versions map[string]time.Time
	err = json.Unmarshal(bs, &versions)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	ferr, err := s.model.RestoreFolderVersions(qs.Get("folder"), versions)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sendJSON(w, errorStringMap(ferr))
}

func (s *service) getFolderErrors(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	folder := qs.Get("folder")
	page, perpage := getPagingParams(qs)

	errors, err := s.model.FolderErrors(folder)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	start := (page - 1) * perpage
	if start >= len(errors) {
		errors = nil
	} else {
		errors = errors[start:]
		if perpage < len(errors) {
			errors = errors[:perpage]
		}
	}

	sendJSON(w, struct {
		Errors  []model.FileError `json:"errors"`
		Folder  string            `json:"folder"`
		Page    int               `json:"page"`
		Perpage int               `json:"perpage"`
	}{
		Errors:  errors,
		Folder:  folder,
		Page:    page,
		Perpage: perpage,
	})
}

func (*service) getSystemBrowse(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	current := qs.Get("current")

	// Default value or in case of error unmarshalling ends up being basic fs.
	var fsType config.FilesystemType
	fsType.UnmarshalText([]byte(qs.Get("filesystem")))

	sendJSON(w, browse(fsType.ToFS(), current))
}

func browse(fsType fs.FilesystemType, current string) []string {
	if current == "" {
		return browseRoots(fsType)
	}

	parent, base := filepath.Split(current)
	ffs := fs.NewFilesystem(fsType, parent)
	files := browseFiles(ffs, base)
	for i := range files {
		files[i] = filepath.Join(parent, files[i])
	}
	return files
}

const (
	matchExact int = iota
	matchCaseIns
	noMatch
)

func checkPrefixMatch(s, prefix string) int {
	if strings.HasPrefix(s, prefix) {
		return matchExact
	}

	// ASCII fast path: byte-wise case-insensitive compare, no allocs.
	// Only valid while every byte examined is ASCII; any non-ASCII
	// byte falls through to the ToLower comparison below. The length
	// guard matters: with len(prefix) > len(s) the ToLower path can
	// still match (e.g. s="İ", prefix="i̇"), so never shortcut it.
	if len(prefix) <= len(s) {
		ascii := true
		for i := 0; i < len(prefix); i++ {
			sb, pb := s[i], prefix[i]
			if sb >= 0x80 || pb >= 0x80 {
				ascii = false
				break
			}
			if sb >= 'A' && sb <= 'Z' {
				sb += 'a' - 'A'
			}
			if pb >= 'A' && pb <= 'Z' {
				pb += 'a' - 'A'
			}
			if sb != pb {
				return noMatch
			}
		}
		if ascii {
			return matchCaseIns
		}
	}

	if strings.HasPrefix(strings.ToLower(s), strings.ToLower(prefix)) {
		return matchCaseIns
	}

	return noMatch
}

func browseRoots(fsType fs.FilesystemType) []string {
	filesystem := fs.NewFilesystem(fsType, "")
	if roots, err := filesystem.Roots(); err == nil {
		return roots
	}

	return nil
}

func browseFiles(ffs fs.Filesystem, search string) []string {
	subdirectories, _ := ffs.DirNames(".")
	pathSeparator := string(fs.PathSeparator)

	exactMatches := make([]string, 0)
	caseInsMatches := make([]string, 0)

	for _, subdirectory := range subdirectories {
		info, err := ffs.Stat(subdirectory)
		if err != nil || !info.IsDir() {
			continue
		}

		switch checkPrefixMatch(subdirectory, search) {
		case matchExact:
			exactMatches = append(exactMatches, subdirectory+pathSeparator)
		case matchCaseIns:
			caseInsMatches = append(caseInsMatches, subdirectory+pathSeparator)
		}
	}

	// sort to return matches in deterministic order (don't depend on file system order)
	slices.Sort(exactMatches)
	slices.Sort(caseInsMatches)
	return append(exactMatches, caseInsMatches...)
}

func (*service) getCPUProf(w http.ResponseWriter, r *http.Request) {
	duration, err := time.ParseDuration(r.FormValue("duration"))
	if err != nil {
		duration = 30 * time.Second
	}
	if duration > maxCPUProfileDuration {
		duration = maxCPUProfileDuration
	}

	filename := fmt.Sprintf("syncthing-cpu-%s-%s-%s-%s.pprof", runtime.GOOS, runtime.GOARCH, build.Version, time.Now().Format("150405")) // hhmmss

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename="+filename)

	if err := pprof.StartCPUProfile(w); err == nil {
		time.Sleep(duration)
		pprof.StopCPUProfile()
	}
}

func (*service) getHeapProf(w http.ResponseWriter, _ *http.Request) {
	filename := fmt.Sprintf("syncthing-heap-%s-%s-%s-%s.pprof", runtime.GOOS, runtime.GOARCH, build.Version, time.Now().Format("150405")) // hhmmss

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename="+filename)

	runtime.GC()
	pprof.WriteHeapProfile(w)
}

func toJsonFileInfoSlice(fs []protocol.FileInfo) []jsonFileInfo {
	res := make([]jsonFileInfo, len(fs))
	for i, f := range fs {
		res[i] = jsonFileInfo(f)
	}
	return res
}

// Type wrappers for nice JSON serialization

type jsonFileInfo protocol.FileInfo

func (f jsonFileInfo) MarshalJSON() ([]byte, error) {
	pf := protocol.FileInfo(f)
	// Build the JSON directly into a buffer, in the same field order as
	// fileIntfJSON, instead of marshaling that struct through
	// encoding/json (which allocates an internal buffer that the outer
	// encoder then copies again). The output must stay byte-identical
	// to json.Marshal(fileIntfJSON{...}); see TestJsonFileInfoGolden.
	//
	// Two fields need care:
	// - Name is the only free-form string: it is escaped inline below,
	//   reproducing encoding/json with SetEscapeHTML (the default for
	//   json.Marshal): <, > and & as \u003c/\u003e/\u0026, \n \r \t
	//   as-is, other controls as \u00xx, U+2028/29 as \u2028/\u2029,
	//   and each invalid UTF-8 byte as \ufffd (one per byte, via
	//   utf8.DecodeRuneInString). strconv.AppendQuote does none of
	//   that, so the loop is written out by hand; see
	//   TestAudit10MarshalJSONNameEquivalence.
	// - Modified is a time.Time: AppendFormat(RFC3339Nano) is only
	//   valid for years in [0, 9999]; outside that range preserve the
	//   error time.Time.MarshalJSON returns instead of emitting
	//   invalid JSON.
	// The platform is usually empty (syncOwnership/syncXattrs off):
	// append the literal rendering of PlatformData{} directly instead
	// of marshaling it (byte-identical, see TestJsonFileInfoGolden).
	// A non-empty platform still goes through json.Marshal.
	var platform []byte
	if pf.Platform != (protocol.PlatformData{}) {
		var err error
		platform, err = json.Marshal(pf.Platform)
		if err != nil {
			return nil, err
		}
	}
	mt := pf.ModTime()
	if y := mt.Year(); y < 0 || y >= 10000 {
		_, err := mt.MarshalJSON()
		return nil, err
	}

	// In the empty case platform is nil and the literal below is
	// appended instead; account for its length in the capacity so
	// the buffer does not have to grow (which would cost back the
	// allocation just saved).
	platformLen := len(platform)
	if platform == nil {
		platformLen = len(`{"Unix":null,"Windows":null,"Linux":null,"Darwin":null,"FreeBSD":null,"NetBSD":null}`)
	}
	buf := make([]byte, 0, 400+len(pf.Name)+16+platformLen+32*len(pf.Version.Counters))
	buf = append(buf, `{"name":`...)
	buf = append(buf, '"')
	for i := 0; i < len(pf.Name); {
		c := pf.Name[i]
		if c < utf8.RuneSelf {
			i++
			switch c {
			case '"', '\\':
				buf = append(buf, '\\', c)
			case '\n':
				buf = append(buf, '\\', 'n')
			case '\r':
				buf = append(buf, '\\', 'r')
			case '\t':
				buf = append(buf, '\\', 't')
			case '<':
				buf = append(buf, `\u003c`...)
			case '>':
				buf = append(buf, `\u003e`...)
			case '&':
				buf = append(buf, `\u0026`...)
			default:
				if c < 0x20 {
					buf = append(buf, `\u00`...)
					buf = append(buf, "0123456789abcdef"[c>>4], "0123456789abcdef"[c&0xf])
				} else {
					buf = append(buf, c)
				}
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(pf.Name[i:])
		if r == utf8.RuneError && size == 1 {
			buf = append(buf, `\ufffd`...)
			i++
			continue
		}
		if r == '\u2028' {
			buf = append(buf, `\u2028`...)
		} else if r == '\u2029' {
			buf = append(buf, `\u2029`...)
		} else {
			buf = append(buf, pf.Name[i:i+size]...)
		}
		i += size
	}
	buf = append(buf, '"')
	// The type is a FILE_INFO_TYPE_* enum name (letters, digits and
	// underscores only), so AppendQuote renders it exactly like
	// encoding/json would.
	buf = append(buf, `,"type":`...)
	buf = strconv.AppendQuote(buf, pf.FileType().String())
	buf = append(buf, `,"size":`...)
	buf = strconv.AppendInt(buf, pf.Size, 10)
	buf = append(buf, `,"deleted":`...)
	buf = strconv.AppendBool(buf, pf.IsDeleted())
	buf = append(buf, `,"invalid":`...)
	buf = strconv.AppendBool(buf, pf.IsInvalid())
	buf = append(buf, `,"ignored":`...)
	buf = strconv.AppendBool(buf, pf.IsIgnored())
	buf = append(buf, `,"mustRescan":`...)
	buf = strconv.AppendBool(buf, pf.MustRescan())
	buf = append(buf, `,"noPermissions":`...)
	buf = strconv.AppendBool(buf, !pf.HasPermissionBits())
	buf = append(buf, `,"modified":`...)
	buf = append(buf, '"')
	buf = mt.AppendFormat(buf, time.RFC3339Nano)
	buf = append(buf, '"')
	// ModifiedBy is a ShortID: same rendering as ShortID.String
	// (base32 of the 8 big-endian bytes, truncated to 7 chars; 0 is "").
	buf = append(buf, `,"modifiedBy":`...)
	buf = append(buf, '"')
	if mb := pf.FileModifiedBy(); mb != 0 {
		var id [8]byte
		binary.BigEndian.PutUint64(id[:], uint64(mb))
		var enc [16]byte
		base32.StdEncoding.Encode(enc[:], id[:])
		buf = append(buf, enc[:protocol.ShortIDStringLength]...)
	}
	buf = append(buf, '"')
	buf = append(buf, `,"sequence":`...)
	buf = strconv.AppendInt(buf, pf.Sequence, 10)
	// Version: same rendering as jsonVersionVector.MarshalJSON, but
	// written straight into this buffer.
	buf = append(buf, `,"version":[`...)
	for i, c := range pf.Version.Counters {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, '"')
		if c.ID != 0 {
			var id [8]byte
			binary.BigEndian.PutUint64(id[:], uint64(c.ID))
			var enc [16]byte
			base32.StdEncoding.Encode(enc[:], id[:])
			buf = append(buf, enc[:protocol.ShortIDStringLength]...)
		}
		buf = append(buf, ':')
		buf = strconv.AppendUint(buf, c.Value, 10)
		buf = append(buf, '"')
	}
	buf = append(buf, ']')
	buf = append(buf, `,"localFlags":`...)
	buf = strconv.AppendUint(buf, uint64(pf.FileLocalFlags()), 10)
	buf = append(buf, `,"platform":`...)
	if platform != nil {
		buf = append(buf, platform...)
	} else {
		buf = append(buf, `{"Unix":null,"Windows":null,"Linux":null,"Darwin":null,"FreeBSD":null,"NetBSD":null}`...)
	}
	// []byte fields are base64 (standard encoding, padded) in JSON:
	// nil renders as null, an empty non-nil slice as "".
	buf = append(buf, `,"blocksHash":`...)
	if pf.BlocksHash == nil {
		buf = append(buf, "null"...)
	} else {
		buf = append(buf, '"')
		buf = base64.StdEncoding.AppendEncode(buf, pf.BlocksHash)
		buf = append(buf, '"')
	}
	buf = append(buf, `,"previousBlocksHash":`...)
	if pf.PreviousBlocksHash == nil {
		buf = append(buf, "null"...)
	} else {
		buf = append(buf, '"')
		buf = base64.StdEncoding.AppendEncode(buf, pf.PreviousBlocksHash)
		buf = append(buf, '"')
	}
	buf = append(buf, `,"numBlocks":`...)
	buf = strconv.AppendInt(buf, int64(len(pf.Blocks)), 10)
	if pf.HasPermissionBits() {
		// "%#o": a leading 0, except 0 itself renders as "0".
		buf = append(buf, `,"permissions":"`...)
		if perm := pf.FilePermissions(); perm == 0 {
			buf = append(buf, '0')
		} else {
			buf = append(buf, '0')
			buf = strconv.AppendUint(buf, uint64(perm), 8)
		}
		buf = append(buf, '"')
	}
	buf = append(buf, '}')
	return buf, nil
}

// fileIntfJSON is the JSON shape of a FileInfo in API responses. It holds
// the same fields fileIntfJSONMap used to put in a map, as a struct so the
// encoder does not pay for map building, key sorting and boxing values
// through any. Key order in the output follows field order here, not
// alphabetical map order; parsed JSON content is identical.
type fileIntfJSON struct {
	Name               string                `json:"name"`
	Type               string                `json:"type"`
	Size               int64                 `json:"size"`
	Deleted            bool                  `json:"deleted"`
	Invalid            bool                  `json:"invalid"`
	Ignored            bool                  `json:"ignored"`
	MustRescan         bool                  `json:"mustRescan"`
	NoPermissions      bool                  `json:"noPermissions"`
	Modified           time.Time             `json:"modified"`
	ModifiedBy         string                `json:"modifiedBy"`
	Sequence           int64                 `json:"sequence"`
	Version            jsonVersionVector     `json:"version"`
	LocalFlags         protocol.FlagLocal    `json:"localFlags"`
	Platform           protocol.PlatformData `json:"platform"`
	BlocksHash         []byte                `json:"blocksHash"`
	PreviousBlocksHash []byte                `json:"previousBlocksHash"`
	NumBlocks          int                   `json:"numBlocks"`
	Permissions        *string               `json:"permissions,omitempty"`
}

func fileIntfJSONMap(f protocol.FileInfo) fileIntfJSON {
	out := fileIntfJSON{
		Name:               f.FileName(),
		Type:               f.FileType().String(),
		Size:               f.Size,
		Deleted:            f.IsDeleted(),
		Invalid:            f.IsInvalid(),
		Ignored:            f.IsIgnored(),
		MustRescan:         f.MustRescan(),
		NoPermissions:      !f.HasPermissionBits(),
		Modified:           f.ModTime(),
		ModifiedBy:         f.FileModifiedBy().String(),
		Sequence:           f.SequenceNo(),
		Version:            jsonVersionVector(f.FileVersion()),
		LocalFlags:         f.FileLocalFlags(),
		Platform:           f.PlatformData(),
		BlocksHash:         f.FileBlocksHash(),
		PreviousBlocksHash: f.PreviousBlocksHash,
	}
	if f.HasPermissionBits() {
		// "%#o": a leading 0, except 0 itself renders as "0".
		// Built in a stack buffer with AppendUint instead of Sprintf.
		perm := f.FilePermissions()
		var buf [12]byte // "%#o" of a uint32 is at most 12 chars
		var permStr string
		if perm == 0 {
			permStr = "0"
		} else {
			buf[0] = '0'
			n := len(strconv.AppendUint(buf[1:1], uint64(perm), 8))
			permStr = string(buf[:1+n])
		}
		out.Permissions = &permStr
	}
	return out
}

type jsonVersionVector protocol.Vector

func (v jsonVersionVector) MarshalJSON() ([]byte, error) {
	// Build ["id:value", ...] directly. Counter IDs are base32-encoded
	// straight into the output buffer from a stack array (ShortID.String
	// would allocate the encoded string); values are decimal; this
	// avoids Sprintf and the intermediate []string.
	buf := make([]byte, 0, len(v.Counters)*16)
	buf = append(buf, '[')
	for i, c := range v.Counters {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, '"')
		if c.ID != 0 {
			// Same rendering as ShortID.String: base32 of the 8
			// big-endian bytes, truncated to ShortIDStringLength.
			// ShortID 0 renders as "".
			var id [8]byte
			binary.BigEndian.PutUint64(id[:], uint64(c.ID))
			var enc [16]byte
			base32.StdEncoding.Encode(enc[:], id[:])
			buf = append(buf, enc[:protocol.ShortIDStringLength]...)
		}
		buf = append(buf, ':')
		buf = strconv.AppendUint(buf, c.Value, 10)
		buf = append(buf, '"')
	}
	buf = append(buf, ']')
	return buf, nil
}

func dirNames(dir string) []string {
	fis, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	var dirs []string
	for _, fi := range fis {
		if fi.IsDir() {
			dirs = append(dirs, filepath.Base(fi.Name()))
		}
	}

	slices.Sort(dirs)
	return dirs
}

func addressIsLocalhost(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		// There was no port, so we assume the address was just a hostname
		host = addr
	}
	host = strings.ToLower(host)
	switch {
	case host == "localhost":
		return true
	case host == "localhost.":
		return true
	case strings.HasSuffix(host, ".localhost"):
		return true
	default:
		ip := net.ParseIP(host)
		if ip == nil {
			// not an IP address
			return false
		}
		return ip.IsLoopback()
	}
}

// shouldRegenerateCertificate checks for certificate expiry or other known
// issues with our API/GUI certificate and returns either nil (leave the
// certificate alone) or an error describing the reason the certificate
// should be regenerated.
func shouldRegenerateCertificate(cert tls.Certificate) error {
	leaf := cert.Leaf
	if leaf == nil {
		// Leaf can be nil or not, depending on how parsed the certificate
		// was when we got it.
		if len(cert.Certificate) < 1 {
			// can't happen
			return errors.New("no certificate in certificate")
		}
		var err error
		leaf, err = x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return err
		}
	}

	if leaf.Subject.String() != leaf.Issuer.String() || len(leaf.IPAddresses) != 0 {
		// The certificate is not self signed, or has IP attributes we don't
		// add, so we leave it alone.
		return nil
	}
	if len(leaf.DNSNames) > 1 {
		// The certificate has more DNS SANs attributes than we ever add, so
		// we leave it alone.
		return nil
	}
	if len(leaf.DNSNames) == 1 && leaf.DNSNames[0] != leaf.Issuer.CommonName {
		// The one SAN is different from the issuer, so it's not one of our
		// newer self signed certificates.
		return nil
	}

	if leaf.NotAfter.Before(time.Now()) {
		return errors.New("certificate has expired")
	}
	if leaf.NotAfter.Before(time.Now().Add(30 * 24 * time.Hour)) {
		return errors.New("certificate will soon expire")
	}

	// On macOS, check for certificates issued on or after July 1st, 2019,
	// with a longer validity time than 825 days.
	cutoff := time.Date(2019, 7, 1, 0, 0, 0, 0, time.UTC)
	if build.IsDarwin &&
		leaf.NotBefore.After(cutoff) &&
		leaf.NotAfter.Sub(leaf.NotBefore) > 825*24*time.Hour {
		return errors.New("certificate incompatible with macOS 10.15 (Catalina)")
	}

	return nil
}

func errorStringMap(errs map[string]error) map[string]*string {
	out := make(map[string]*string, len(errs))
	for s, e := range errs {
		out[s] = errorString(e)
	}
	return out
}

func errorString(err error) *string {
	if err != nil {
		msg := err.Error()
		return &msg
	}
	return nil
}

type discoveryStatusEntry struct {
	Error *string `json:"error"`
}

func discoveryStatusMap(errs map[string]error) map[string]discoveryStatusEntry {
	out := make(map[string]discoveryStatusEntry, len(errs))
	for s, e := range errs {
		out[s] = discoveryStatusEntry{
			Error: errorString(e),
		}
	}
	return out
}

// sanitizedHostname returns the given name in a suitable form for use as
// the common name in a certificate, or an error.
func sanitizedHostname(name string) (string, error) {
	// Remove diacritics and non-alphanumerics. This works by first
	// transforming into normalization form D (things with diacriticals are
	// split into the base character and the mark) and then removing
	// undesired characters.
	t := transform.Chain(
		// Split runes with diacritics into base character and mark.
		norm.NFD,
		// Leave only [A-Za-z0-9-.].
		runes.Remove(runes.Predicate(func(r rune) bool {
			return r > unicode.MaxASCII ||
				!unicode.IsLetter(r) && !unicode.IsNumber(r) &&
					r != '.' && r != '-'
		})),
	)
	name, _, err := transform.String(t, name)
	if err != nil {
		return "", err
	}

	// Name should not start or end with a dash or dot.
	name = strings.Trim(name, "-.")

	// Name should not be empty.
	if name == "" {
		return "", errors.New("no suitable name")
	}

	return strings.ToLower(name), nil
}

func isFolderNotFound(err error) bool {
	for _, target := range []error{
		model.ErrFolderMissing,
		model.ErrFolderPaused,
		model.ErrFolderNotRunning,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func httpError(w http.ResponseWriter, err error) {
	if errors.Is(err, upgrade.ErrUpgradeUnsupported) {
		http.Error(w, upgrade.ErrUpgradeUnsupported.Error(), http.StatusNotImplemented)
	} else {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

type bufferedResponseWriter struct {
	io.Writer
}

func (w bufferedResponseWriter) WriteHeader(int) {}
func (w bufferedResponseWriter) Header() http.Header {
	return http.Header{}
}
