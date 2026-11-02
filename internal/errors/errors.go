package errors

import (
	"fmt"
	"log"
)

func LogError(err error, msg string, args ...any) {
	if err != nil {
		msg += ": %v"
		args = append(args, err)
	}
	log.Printf("[ERROR] %s", fmt.Sprintf(msg, args...))
}

func LogWarn(msg string, args ...any) {
	log.Printf("[WARN] %s", fmt.Sprintf(msg, args...))
}

func LogInfo(msg string, args ...any) {
	log.Printf("[INFO] %s", fmt.Sprintf(msg, args...))
}
