package service

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/compose-spec/compose-go/v2/template"
	"github.com/compose-spec/compose-go/v2/types"
	"gopkg.in/yaml.v3"
)

// containerPortValue is the number a container port written as a reference stands for, as
// docker resolves it: what the runtime defines (PUID, TZ, the environment of this process) wins
// over the app's `.env`, then comes the reference's own default.
func containerPortValue(written string, dotEnv map[string]string) (int, error) {
	value, err := template.Substitute(written, func(key string) (string, bool) {
		if value, ok := runtimeEnvLookup(key); ok {
			return value, true
		}
		value, ok := dotEnv[key]
		return value, ok
	})
	if err != nil {
		return 0, err
	}
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil || port == 0 {
		return 0, fmt.Errorf("the container port %s is %q, not a port: set it in .env or give the reference a default (${NAME:-80})", written, value)
	}
	return int(port), nil
}

// keptTargetShortSyntax is a port that carries keptTargetKey in the short syntax the file wrote
// it in: the only form in which compose keeps a reference in the container port, and the one the
// editing load reads again. A number that is no longer the one shown means the user typed it over
// the reference: it is refused rather than written over `${...}` or dropped without a word.
func keptTargetShortSyntax(port types.ServicePortConfig) (string, error) {
	kept, _ := port.Extensions[keptTargetKey].(map[string]any)
	written, _ := kept["written"].(string)
	// a save resolves `written` when its variable has left .env since the editor got it: the
	// number it became must not be written as if it were the reference
	if written == "" || keptToken.FindString(written) != written || strings.HasPrefix(written, "$$") {
		return "", fmt.Errorf("%s.written is %q, not a .env reference (has its variable left .env?): write the port again", keptTargetKey, written)
	}
	if fmt.Sprint(kept["shown"]) != strconv.FormatUint(uint64(port.Target), 10) {
		return "", fmt.Errorf("the container port is written %s in the file: change its value in .env, or remove %s from the port to write the number %d instead", written, keptTargetKey, port.Target)
	}
	if port.Name != "" || port.AppProtocol != "" || (port.Mode != "" && port.Mode != "ingress") || len(port.Extensions) != 1 {
		return "", fmt.Errorf("the container port written %s is kept in the short syntax, which has no name, app_protocol, mode or x- key", written)
	}

	short := written
	if port.Published != "" {
		host := port.Published
		if ip := port.HostIP; ip != "" {
			if strings.Contains(ip, ":") {
				ip = "[" + ip + "]"
			}
			host = ip + ":" + host
		}
		short = host + ":" + written
	} else if port.HostIP != "" {
		return "", fmt.Errorf("the container port written %s needs a host port beside its host IP", written)
	}

	switch port.Protocol {
	case "tcp":
	case "udp", "sctp":
		short += "/" + port.Protocol
	default:
		return "", fmt.Errorf("the container port written %s needs one protocol (tcp or udp), not %q", written, port.Protocol)
	}
	return short, nil
}

// checkKeptTargets refuses a project whose kept container ports cannot be written back.
func checkKeptTargets(app *ComposeApp) error {
	for name, service := range app.Services {
		for i, port := range service.Ports {
			if _, ok := port.Extensions[keptTargetKey]; !ok {
				continue
			}
			if _, err := keptTargetShortSyntax(port); err != nil {
				return fmt.Errorf("services.%s.ports[%d]: %w", name, i, err)
			}
		}
	}
	return nil
}

// MarshalYAML is what every write of an app to its docker-compose.yml goes through (a settings
// save, a refresh, an update, an install): a port carrying keptTargetKey goes back to the short
// syntax with the reference as written, so the file never gets the number the editor was shown.
// EditorYAMLFromComposeApp is the one marshal that keeps the key, for the editor to send back.
func (a ComposeApp) MarshalYAML() (any, error) {
	project := types.Project(a)
	if !hasKeptTarget(&a) {
		return &project, nil // every other app: marshalled exactly as before
	}
	var doc yaml.Node
	if err := doc.Encode(&project); err != nil {
		return nil, err
	}

	for name, service := range a.Services {
		for i, port := range service.Ports {
			if _, ok := port.Extensions[keptTargetKey]; !ok {
				continue
			}
			short, err := keptTargetShortSyntax(port)
			if err != nil {
				return nil, fmt.Errorf("services.%s.ports[%d]: %w", name, i, err)
			}
			ports := mappingValue(mappingValue(mappingValue(&doc, "services"), name), "ports")
			if ports == nil || ports.Kind != yaml.SequenceNode || i >= len(ports.Content) {
				return nil, fmt.Errorf("services.%s.ports[%d]: not found in the YAML of the app", name, i)
			}
			ports.Content[i] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: short, Style: yaml.DoubleQuotedStyle}
		}
	}
	return &doc, nil // Node.Encode leaves the root mapping in doc, not a document
}

func hasKeptTarget(app *ComposeApp) bool {
	for _, service := range app.Services {
		for _, port := range service.Ports {
			if _, ok := port.Extensions[keptTargetKey]; ok {
				return true
			}
		}
	}
	return false
}

// mappingValue is the value of key in a mapping node (or the document holding one), nil if none.
func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node != nil && node.Kind == yaml.DocumentNode && len(node.Content) == 1 {
		node = node.Content[0]
	}
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

// EditorYAMLFromComposeApp is the YAML the settings window edits: GenerateYAMLFromComposeApp
// with every keptTargetKey left on its port, for the save (ComposeAppFromSettingsYAML) to find.
func EditorYAMLFromComposeApp(compose ComposeApp) ([]byte, error) {
	return yaml.Marshal((*types.Project)(&compose))
}
