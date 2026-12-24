package mailer

import (
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/aidenappl/lattice-api/env"
)

// Email is one alert. Courier sends it through the org template `generic`
// as structured data; the SMTP path renders Body with renderEmail, exactly as
// before the Courier template existed.
type Email struct {
	Event      string // notification event type; "" for the test mail
	Status     string // the generic template's status colour: error, warning, info or success
	Subject    string // without the "[Lattice] " prefix
	Title      string
	Preheader  string
	Intro      string // plain text, escaped when sent
	Facts      []Fact
	Detail     *Fact // a long value (error, panic) shown in its own section
	Path       string
	ButtonText string
	Body       string // the SMTP body: today's text, <strong>/<em> allowed
}

// Fact is one labelled detail. Both parts are plain text.
type Fact struct {
	Label string
	Value string
}

// brand is the appleby.cloud family look, shared by every Lattice email.
var brand = map[string]any{
	"brand_color":            "#2563eb",
	"button_text_color":      "#ffffff",
	"link_color":             "#2563eb",
	"dark_brand_color":       "#60a5fa",
	"dark_button_text_color": "#0b1220",
	"dark_link_color":        "#60a5fa",
	"logo_url":               "https://courier.appleby.cloud/email/lattice.png",
	"logo_width":             48,
	"logo_height":            48,
	"logo_alt":               "Lattice",
	"company_name":           "Lattice",
}

// webURL is the Lattice console's base URL, always https.
func webURL() string {
	u := strings.TrimRight(strings.TrimSpace(env.WebURL), "/")
	if !strings.HasPrefix(u, "https://") {
		return "https://lattice.appleby.cloud"
	}
	return u
}

// Data is the `generic` template data for e. body and section bodies are raw
// HTML in the template, so their values are escaped here; facts are text the
// template escapes.
func (e Email) Data() map[string]any {
	d := make(map[string]any, len(brand)+10)
	for k, v := range brand {
		d[k] = v
	}
	base := webURL()
	d["logo_href"] = base
	d["subject"] = "[Lattice] " + e.Subject
	d["title"] = e.Title
	if e.Preheader != "" {
		d["preheader"] = e.Preheader
	}
	if e.Status != "" {
		d["status"] = e.Status
	}
	if e.Intro != "" {
		d["body"] = "<p>" + html.EscapeString(e.Intro) + "</p>"
	}
	if len(e.Facts) > 0 {
		facts := make([]map[string]any, 0, len(e.Facts))
		for _, f := range e.Facts {
			facts = append(facts, map[string]any{"label": f.Label, "value": f.Value})
		}
		d["facts"] = facts
	}
	sections := []map[string]any{}
	if e.Detail != nil {
		sections = append(sections, map[string]any{
			"heading": e.Detail.Label,
			"body":    `<code style="word-break:break-word;white-space:pre-wrap">` + html.EscapeString(e.Detail.Value) + `</code>`,
		})
	}
	if len(sections) > 0 {
		d["sections"] = sections
	}
	if e.Path != "" {
		d["action_button_url"] = base + e.Path
		d["action_button_text"] = e.ButtonText
	}
	d["hide_unsubscribe"] = true
	d["footer_text"] = `You get this because Lattice alert email is on. <a href="` + base + `/notifications" style="color:inherit;text-decoration:underline">Choose which alerts you get</a>.`
	return d
}

// when formats an event time for a fact.
func when(t time.Time) string {
	return t.UTC().Format("Jan 2, 2006 15:04 UTC")
}

// WorkerDisconnectedEmail: a worker's WebSocket dropped and stayed down past
// the grace period.
func WorkerDisconnectedEmail(workerID int, name string, at time.Time) Email {
	return Email{
		Event:      "worker.disconnected",
		Status:     "warning",
		Subject:    "Worker Disconnected",
		Title:      name + " is offline",
		Preheader:  "Lattice lost its connection to the worker and it hasn't come back.",
		Intro:      "Lattice lost its WebSocket connection to this worker. A network interruption, a restart or a crash can cause it.",
		Facts:      []Fact{{"Worker", name}, {"Disconnected", when(at)}},
		Path:       fmt.Sprintf("/workers/%d", workerID),
		ButtonText: "View worker",
		Body:       fmt.Sprintf("<strong>%s</strong> has gone offline.\n\nThe WebSocket connection to this worker was lost. This could be caused by a network interruption, a restart, or a crash.\n\nCheck the worker status in the Lattice dashboard for more details.", name),
	}
}

// WorkerCrashedEmail: the runner reported an unrecoverable panic.
func WorkerCrashedEmail(workerID int, name, goroutine, panicMsg string, at time.Time) Email {
	return Email{
		Event:      "worker.crash",
		Status:     "error",
		Subject:    "Worker Crashed",
		Title:      name + " crashed",
		Preheader:  "The runner panicked and needs a restart; systemd restarts it if configured.",
		Intro:      "The runner hit an unrecoverable panic and stopped. If it runs as a systemd service, it restarts on its own.",
		Facts:      []Fact{{"Worker", name}, {"Goroutine", goroutine}, {"Crashed", when(at)}},
		Detail:     &Fact{"Panic", panicMsg},
		Path:       fmt.Sprintf("/workers/%d", workerID),
		ButtonText: "View worker",
		Body:       fmt.Sprintf("<strong>%s</strong> experienced an unrecoverable panic.\n\n<strong>Goroutine:</strong> %s\n<strong>Panic:</strong> %s\n\nThe runner process has crashed and will need to be restarted. If the runner is configured as a systemd service, it should restart automatically.", name, goroutine, panicMsg),
	}
}

// ContainerUnhealthyEmail: a container failed its health check enough times
// in a row. containerID 0 links the container list.
func ContainerUnhealthyEmail(containerID int, name string, at time.Time) Email {
	path := "/containers"
	if containerID > 0 {
		path = fmt.Sprintf("/containers/%d", containerID)
	}
	return Email{
		Event:      "container.unhealthy",
		Status:     "warning",
		Subject:    "Container Unhealthy",
		Title:      name + " is unhealthy",
		Preheader:  "Its health check keeps returning a non-zero exit code.",
		Intro:      "The container is failing its health check: the check command keeps exiting non-zero. Its logs and health check settings usually say why.",
		Facts:      []Fact{{"Container", name}, {"Reported", when(at)}},
		Path:       path,
		ButtonText: "View container",
		Body:       fmt.Sprintf("Container <strong>%s</strong> is failing its health check.\n\nThe container's health status has changed to unhealthy. This typically means the health check command is returning a non-zero exit code.\n\nReview the container logs and health check configuration in the Lattice dashboard.", name),
	}
}

// DeploymentTriggeredEmail: a person or a deploy token started a stack
// deployment.
func DeploymentTriggeredEmail(deploymentID int, stack, by, strategy string, containers int, at time.Time) Email {
	return Email{
		Event:      "deployment.triggered",
		Status:     "info",
		Subject:    "Deployment Triggered",
		Title:      "Deploying " + stack,
		Preheader:  fmt.Sprintf("Started by %s: %d containers, %s strategy.", by, containers, strategy),
		Intro:      "A deployment of this stack has started. Lattice emails again when it succeeds or fails.",
		Facts:      []Fact{{"Stack", stack}, {"Started by", by}, {"Strategy", strategy}, {"Containers", fmt.Sprint(containers)}, {"Started", when(at)}},
		Path:       fmt.Sprintf("/deployments/%d", deploymentID),
		ButtonText: "View deployment",
		Body:       fmt.Sprintf("Stack <strong>%s</strong> deployment triggered by <strong>%s</strong>.\n\nStrategy: %s\nContainers: %d", stack, by, strategy, containers),
	}
}

// ContainerRecreatedEmail: a deploy token recreated one container
// (?container=name); it is a deployment.triggered event.
func ContainerRecreatedEmail(stackID int, stack, container, token string, at time.Time) Email {
	return Email{
		Event:      "deployment.triggered",
		Status:     "info",
		Subject:    "Deployment Triggered",
		Title:      "Recreating " + container,
		Preheader:  fmt.Sprintf("Deploy token %s is recreating one container in %s.", token, stack),
		Intro:      "A deploy token asked Lattice to recreate this one container with its latest image.",
		Facts:      []Fact{{"Container", container}, {"Stack", stack}, {"Deploy token", token}, {"Started", when(at)}},
		Path:       fmt.Sprintf("/stacks/%d", stackID),
		ButtonText: "View stack",
		Body:       fmt.Sprintf("Container <strong>%s</strong> in stack <strong>%s</strong> recreated via deploy token <strong>%s</strong>.", container, stack, token),
	}
}

// DeploymentFailedEmail: a deployment failed and was rolled back. stack may
// be "" when the stack couldn't be read.
func DeploymentFailedEmail(deploymentID int, stack, message string, at time.Time) Email {
	label := fmt.Sprintf("Deployment #%d", deploymentID)
	legacy := label
	title := label + " failed"
	if stack != "" {
		legacy = fmt.Sprintf("<strong>%s</strong> (Deployment #%d)", stack, deploymentID)
		title = "Deploying " + stack + " failed"
	}
	facts := []Fact{}
	if stack != "" {
		facts = append(facts, Fact{"Stack", stack})
	}
	facts = append(facts, Fact{"Deployment", fmt.Sprintf("#%d", deploymentID)}, Fact{"Failed", when(at)})
	return Email{
		Event:      "deployment.failed",
		Status:     "error",
		Subject:    "Deployment Failed",
		Title:      title,
		Preheader:  "Containers it had already updated were rolled back.",
		Intro:      "The deployment failed. Any containers it had already updated were rolled back to their previous state. The deployment log has the details.",
		Facts:      facts,
		Detail:     &Fact{"Error", message},
		Path:       fmt.Sprintf("/deployments/%d", deploymentID),
		ButtonText: "View deployment log",
		Body:       fmt.Sprintf("%s has failed.\n\n<strong>Error:</strong> %s\n\nAny successfully updated containers have been rolled back to their previous state. Review the deployment logs in the Lattice dashboard for details.", legacy, message),
	}
}

// DeploymentSucceededEmail: every container in the deployment is updated
// and running. stack may be "".
func DeploymentSucceededEmail(deploymentID int, stack string, at time.Time) Email {
	label := fmt.Sprintf("Deployment #%d", deploymentID)
	legacy := label
	title := label + " succeeded"
	if stack != "" {
		legacy = fmt.Sprintf("<strong>%s</strong> (Deployment #%d)", stack, deploymentID)
		title = stack + " deployed"
	}
	facts := []Fact{}
	if stack != "" {
		facts = append(facts, Fact{"Stack", stack})
	}
	facts = append(facts, Fact{"Deployment", fmt.Sprintf("#%d", deploymentID)}, Fact{"Finished", when(at)})
	return Email{
		Event:      "deployment.success",
		Status:     "success",
		Subject:    "Deployment Successful",
		Title:      title,
		Preheader:  "Every container is updated and running.",
		Intro:      "The deployment finished: every container is updated and running.",
		Facts:      facts,
		Path:       fmt.Sprintf("/deployments/%d", deploymentID),
		ButtonText: "View deployment",
		Body:       fmt.Sprintf("%s deployed successfully.\n\nAll containers have been updated and are running.", legacy),
	}
}

// AutoDeployEmail: the registry watcher saw a new digest for a tag a stack
// auto-deploys.
func AutoDeployEmail(stackID int, stack, container, image, tag string, at time.Time) Email {
	ref := image + ":" + tag
	return Email{
		Event:      "image.auto_deploy_requested",
		Status:     "info",
		Subject:    "Auto-Deploy Triggered",
		Title:      "New image for " + stack,
		Preheader:  ref + " changed in the registry.",
		Intro:      "Lattice saw a new version of this image in the registry and requested an auto-deploy.",
		Facts:      []Fact{{"Stack", stack}, {"Container", container}, {"Image", ref}, {"Detected", when(at)}},
		Path:       fmt.Sprintf("/stacks/%d", stackID),
		ButtonText: "View stack",
		Body:       fmt.Sprintf("New image version detected for %s:%s in stack %q. Auto-deploy requested.", image, tag, stack),
	}
}

// TestEmail is the email settings page's "Send test email".
func TestEmail() Email {
	return Email{
		Status:     "info",
		Subject:    "Test Email",
		Title:      "Alert email works",
		Preheader:  "Lattice can reach your alert recipients.",
		Intro:      "This is a test email from Lattice. If you can read it, alert email is set up correctly.",
		Path:       "/settings",
		ButtonText: "Open settings",
		Body:       "This is a test email from Lattice. If you received this, your SMTP configuration is working correctly.",
	}
}
