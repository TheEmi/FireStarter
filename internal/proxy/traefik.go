package proxy

// Traefik mode.
//
// FireStarter does not listen on 80/443. A Traefik instance polls the dynamic
// configuration built by TraefikConfig through its HTTP provider and routes the
// app domains itself, with its own certificates and middlewares.
//
// Always-on apps are routed straight to <guest ip>:<port>. Scale-to-zero apps
// are routed to FireStarter's wake endpoint (Traefik.WakeListen), which is the
// built-in proxy handler without TLS: it holds the request, wakes the VM and
// forwards. Traefik keeps the Host header, so the endpoint finds the app.

import (
	"fmt"
	"strings"

	"firestarter/internal/store"
)

// RedirectMiddleware is defined in the generated configuration.
const RedirectMiddleware = "firestarter-redirect-https"

// WakeURL is the address Traefik uses for scale-to-zero apps.
func WakeURL(t store.TraefikSettings) string {
	if t.WakeURL != "" {
		return strings.TrimRight(t.WakeURL, "/")
	}
	return "http://" + t.WakeListen
}

// RouterName is the router/service name of an app, readable in Traefik's dashboard.
func RouterName(a store.App) string {
	var b strings.Builder
	for _, c := range strings.ToLower(a.Name) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteRune(c)
		} else {
			b.WriteByte('-')
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "fs-" + a.ID
	}
	return "fs-" + slug + "-" + a.ID
}

// DashboardRouter is the router/service name of the dashboard domain.
const DashboardRouter = "firestarter-dashboard"

// TraefikConfig builds Traefik's dynamic configuration for all apps with
// domains, and for the dashboard domain (served from dashboardURL) if set.
func TraefikConfig(apps []store.App, t store.TraefikSettings, dashboardDomain, dashboardURL string) map[string]any {
	routers := map[string]any{}
	services := map[string]any{}
	// The redirect middleware is always defined: Traefik rejects an empty
	// "http" section and skips empty configurations, which would leave stale
	// routes in place once the last app (or traefik mode) is gone.
	middlewares := map[string]any{
		RedirectMiddleware: map[string]any{"redirectScheme": map[string]any{"scheme": "https", "permanent": true}},
	}
	for _, a := range apps {
		if a.Net.IP == "" || a.Net.ProxyPort == 0 || len(a.Net.Domains) == 0 {
			continue
		}
		name := RouterName(a)
		target := fmt.Sprintf("http://%s:%d", a.Net.IP, a.Net.ProxyPort)
		if a.Runtime.Scale.ToZero {
			target = WakeURL(t)
		}
		services[name] = map[string]any{"loadBalancer": map[string]any{
			"servers": []any{map[string]any{"url": target}}, "passHostHeader": true,
		}}
		hosts := make([]string, 0, len(a.Net.Domains))
		for _, d := range a.Net.Domains {
			hosts = append(hosts, "Host(`"+d+"`)")
		}
		rule := strings.Join(hosts, " || ")
		router := func(ep string, mws []string) map[string]any {
			r := map[string]any{"rule": rule, "service": name, "entryPoints": []string{ep}}
			if len(mws) > 0 {
				r["middlewares"] = mws
			}
			return r
		}
		if !t.TLS {
			routers[name] = router(t.HTTPEntryPoint, a.Net.Middlewares)
			continue
		}
		r := router(t.HTTPSEntryPoint, a.Net.Middlewares)
		tls := map[string]any{}
		if t.CertResolver != "" {
			tls["certResolver"] = t.CertResolver
		}
		r["tls"] = tls
		routers[name] = r
		if t.HTTPEntryPoint == "" {
			continue
		}
		if t.RedirectHTTPS {
			routers[name+"-http"] = router(t.HTTPEntryPoint, []string{RedirectMiddleware})
		} else {
			routers[name+"-http"] = router(t.HTTPEntryPoint, a.Net.Middlewares)
		}
	}
	if dashboardDomain != "" && dashboardURL != "" {
		services[DashboardRouter] = map[string]any{"loadBalancer": map[string]any{
			"servers": []any{map[string]any{"url": dashboardURL}}, "passHostHeader": true,
		}}
		rule := "Host(`" + dashboardDomain + "`)"
		if t.TLS {
			r := map[string]any{"rule": rule, "service": DashboardRouter, "entryPoints": []string{t.HTTPSEntryPoint}}
			tls := map[string]any{}
			if t.CertResolver != "" {
				tls["certResolver"] = t.CertResolver
			}
			r["tls"] = tls
			routers[DashboardRouter] = r
			if t.HTTPEntryPoint != "" { // never the dashboard over plain HTTP next to HTTPS
				routers[DashboardRouter+"-http"] = map[string]any{"rule": rule, "service": DashboardRouter,
					"entryPoints": []string{t.HTTPEntryPoint}, "middlewares": []string{RedirectMiddleware}}
			}
		} else {
			routers[DashboardRouter] = map[string]any{"rule": rule, "service": DashboardRouter, "entryPoints": []string{t.HTTPEntryPoint}}
		}
	}
	httpCfg := map[string]any{"middlewares": middlewares}
	if len(routers) > 0 {
		httpCfg["routers"] = routers
		httpCfg["services"] = services
	}
	return map[string]any{"http": httpCfg}
}
