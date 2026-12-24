package descriptor

import (
	"fmt"
	"regexp"
	"sort"
)

var memoryQuantity = regexp.MustCompile(`^[1-9][0-9]*(Ki|Mi|Gi|Ti|k|M|G|T)?$`)

// MemoryError is the first mistake in [deploy.memory]: an app the cluster does not have (the limit would silently not apply), or
// a value that is not a Kubernetes memory quantity. nil when there is none.
func (c *Cluster) MemoryError() error {
	names := make([]string, 0, len(c.Deploy.Memory))
	for n := range c.Deploy.Memory {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if c.App(n) == nil {
			return fmt.Errorf("[deploy.memory] %q is not an [[app]] of this cluster", n)
		}
		if v := c.Deploy.Memory[n]; !memoryQuantity.MatchString(v) {
			return fmt.Errorf("[deploy.memory] %q = %q is not a memory size such as \"512Mi\" or \"1Gi\"", n, v)
		}
	}
	return nil
}
