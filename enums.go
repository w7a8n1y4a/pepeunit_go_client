package pepeunit

type LogLevel string

const (
	LogLevelDebug    LogLevel = "Debug"
	LogLevelInfo     LogLevel = "Info"
	LogLevelWarning  LogLevel = "Warning"
	LogLevelError    LogLevel = "Error"
	LogLevelCritical LogLevel = "Critical"
)

var logLevels = map[LogLevel]int{
	LogLevelDebug: 0, LogLevelInfo: 1, LogLevelWarning: 2, LogLevelError: 3, LogLevelCritical: 4,
}

func (l LogLevel) GetIntLevel() int { return logLevels[l] }

type RestartMode string

const (
	RestartModeRestartPopen RestartMode = "restart_popen"
	RestartModeRestartExec  RestartMode = "restart_exec"
	RestartModeNoRestart    RestartMode = "no_restart"
)
