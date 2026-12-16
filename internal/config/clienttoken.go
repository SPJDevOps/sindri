package config

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

// clientTokenVar holds the credential of `sindri apply` and `sindri diff`.
const clientTokenVar = "SINDRI_TOKEN"

// refuseClientToken reports a reference to the client's own credential in
// desired state. Whoever can change a manifest could otherwise read the token
// of the job that applies it, for example by putting it in an upstream URL. It
// runs before expansion, and refuses the reference whether or not the variable
// is set, so `config check` finds it on a machine that holds no token.
func refuseClientToken(node *yaml.Node) error {
	return walkClientToken(node, map[*yaml.Node]bool{})
}

// walkClientToken follows aliases, because an anchor may sit in a section of
// sindri.yaml where the reference is allowed. The seen set ends a cycle.
func walkClientToken(node *yaml.Node, seen map[*yaml.Node]bool) error {
	if node == nil || seen[node] {
		return nil
	}
	seen[node] = true

	if node.Kind == yaml.ScalarNode {
		found := false
		// A malformed reference is for expandNode to report. Every name is
		// answered, so the scan reaches the end of a well-formed string.
		_, _ = expandString(node.Value, func(name string) (string, bool) {
			found = found || name == clientTokenVar
			return "", true
		})
		if found {
			return fmt.Errorf("line %d: ${%s} is the credential of sindri apply and may not be used in repositories, lifecycle, or policy",
				node.Line, clientTokenVar)
		}
		return nil
	}

	if err := walkClientToken(node.Alias, seen); err != nil {
		return err
	}
	for _, child := range node.Content {
		if err := walkClientToken(child, seen); err != nil {
			return err
		}
	}
	return nil
}

// refuseClientTokenInShortForm checks the sections of a sindri.yaml that are
// desired state. The rest is the server's own settings, where
// `auth: ${SINDRI_TOKEN}` is how the bootstrap token is set.
func refuseClientTokenInShortForm(root *yaml.Node) error {
	if root.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		switch root.Content[i].Value {
		case sectionRepos, sectionLifecycle, sectionDefaults:
			if err := refuseClientToken(root.Content[i+1]); err != nil {
				return err
			}
		}
	}
	return nil
}
