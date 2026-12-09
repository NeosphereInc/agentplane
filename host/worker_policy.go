package host

import (
	"encoding/json"
	"fmt"
	"regexp"
)

// Match complete capability names. Longest makes an expression such as
// "edit|edit_image" match the complete second alternative. MarshalText on
// regexp.Regexp carries the original expressions through trusted worker IPC.
type WorkerPatterns []*regexp.Regexp

func (patterns *WorkerPatterns) UnmarshalJSON(data []byte) error {
	var expressions []*string
	if err := json.Unmarshal(data, &expressions); err != nil {
		return err
	}
	if expressions == nil {
		return fmt.Errorf("worker policy must be an array of regex strings")
	}
	compiled := make(WorkerPatterns, 0, len(expressions))
	for i, expression := range expressions {
		if expression == nil {
			return fmt.Errorf("worker policy regex %d must be a string", i)
		}
		re, err := regexp.Compile(*expression)
		if err != nil {
			return fmt.Errorf("invalid worker policy regex %d: %w", i, err)
		}
		re.Longest()
		compiled = append(compiled, re)
	}
	*patterns = compiled
	return nil
}

func (patterns WorkerPatterns) matches(name string) bool {
	for _, re := range patterns {
		if span := re.FindStringIndex(name); span != nil && span[0] == 0 && span[1] == len(name) {
			return true
		}
	}
	return false
}

var defaultWorkerTools = WorkerPatterns{regexp.MustCompile(`internet_search|(?:generate|edit|describe)_image|download_image_from_url`)}

func (c Config) allowedWorkerTool(name string) bool {
	if c.AllowedWorkerTools == nil {
		return defaultWorkerTools.matches(name)
	}
	return c.AllowedWorkerTools.matches(name)
}
