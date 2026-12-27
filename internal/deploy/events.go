package deploy

import (
	"fmt"
	"strings"
	"time"

	"firestarter/internal/notify"
	"firestarter/internal/storage"
	"firestarter/internal/store"
)

// event sends a notification if a notifier is configured.
func (m *Manager) event(e notify.Event) {
	if m.Notify != nil {
		m.Notify.Send(e)
	}
}

func appRef(a store.App) *notify.AppRef {
	return &notify.AppRef{ID: a.ID, Name: a.Name, Group: a.Group}
}

func depRef(d store.Deployment) *notify.Deployment {
	return &notify.Deployment{ID: d.ID, Commit: d.Commit, Message: d.Message, Trigger: d.Trigger, Error: d.Error}
}

func short(commit string) string {
	if len(commit) > 7 {
		return commit[:7]
	}
	return commit
}

func (m *Manager) deployEvent(app store.App, d store.Deployment, ok bool, took time.Duration, errMsg string) {
	what := short(d.Commit)
	if d.Message != "" {
		subject := strings.SplitN(d.Message, "\n", 2)[0]
		if what != "" {
			what += ": "
		}
		what += subject
	}
	e := notify.Event{App: appRef(app), Deployment: depRef(d), URL: fmt.Sprintf("/apps/%s/deployments?d=%s", app.ID, d.ID)}
	if ok {
		e.Kind, e.Title = notify.DeploySucceeded, app.Name+" deployed"
		e.Message = strings.TrimSpace(fmt.Sprintf("%s (%s, took %s)", what, d.Trigger, took.Round(time.Second)))
	} else {
		e.Kind, e.Title = notify.DeployFailed, app.Name+" deployment failed"
		e.Message = strings.TrimSpace(fmt.Sprintf("%s (%s)", what, d.Trigger))
		e.Deployment.Error = errMsg
	}
	m.event(e)
}

// healthEvent reports an app turning unhealthy (two failed checks in a row,
// so a VM that is still booting does not alert) and recovering afterwards.
func (m *Manager) healthEvent(a store.App, now Health) {
	m.mu.Lock()
	if m.healthFails == nil {
		m.healthFails, m.healthAlerted = map[string]int{}, map[string]bool{}
	}
	send := false
	if now.OK {
		m.healthFails[a.ID] = 0
		send = m.healthAlerted[a.ID]
		m.healthAlerted[a.ID] = false
	} else {
		m.healthFails[a.ID]++
		if m.healthFails[a.ID] == 2 && !m.healthAlerted[a.ID] {
			send, m.healthAlerted[a.ID] = true, true
		}
	}
	m.mu.Unlock()
	if !send {
		return
	}
	e := notify.Event{App: appRef(a), URL: "/apps/" + a.ID}
	if now.OK {
		e.Kind, e.Title, e.Message = notify.Recovered, a.Name+" is healthy again", "Health check "+a.Runtime.HealthPath+" passes."
	} else {
		e.Kind, e.Title = notify.Unhealthy, a.Name+" is unhealthy"
		e.Message = fmt.Sprintf("Health check %s failed: %s", a.Runtime.HealthPath, now.Error)
	}
	m.event(e)
}

// checkDisk notifies (at most every six hours) when free space on the data
// directory drops below the configured floor.
func (m *Manager) checkDisk() {
	st := m.Store.Settings().Storage
	if st.MinFreeGB <= 0 {
		return
	}
	free, total := storage.Free(m.DataDir)
	if total == 0 || free >= uint64(st.MinFreeGB)<<30 {
		return
	}
	m.mu.Lock()
	due := time.Since(m.diskWarned) > 6*time.Hour
	if due {
		m.diskWarned = time.Now()
	}
	m.mu.Unlock()
	if due {
		m.event(notify.Event{Kind: notify.DiskLow, Title: "Low disk space",
			Message: fmt.Sprintf("%s free in %s; builds need %d GiB. Run a cleanup or free space.", human(int64(free)), m.DataDir, st.MinFreeGB),
			URL:     "/storage"})
	}
}
