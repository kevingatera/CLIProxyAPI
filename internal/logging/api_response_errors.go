package logging

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
)

// apiResponseErrorKey is the gin context key handlers append terminal API errors to.
const apiResponseErrorKey = "API_RESPONSE_ERROR"

// APIResponseErrors returns the terminal API errors handlers recorded for the request.
func APIResponseErrors(c *gin.Context) []*interfaces.ErrorMessage {
	if c == nil {
		return nil
	}
	if apiResponseError, exists := c.Get(apiResponseErrorKey); exists {
		if apiErrors, ok := apiResponseError.([]*interfaces.ErrorMessage); ok {
			return apiErrors
		}
	}
	return nil
}

// ActionableAPIResponseErrorStatus returns the HTTP status of the latest recorded error that is
// not a client cancellation, or 0 when there is none. A streamed response commits its 200 before
// it can fail, so this is the status that says how the request actually ended.
func ActionableAPIResponseErrorStatus(apiErrors []*interfaces.ErrorMessage) int {
	for i := len(apiErrors) - 1; i >= 0; i-- {
		errMsg := apiErrors[i]
		if errMsg == nil || clienterror.IsClientCancellation(errMsg.StatusCode, errMsg.Error) {
			continue
		}
		if errMsg.StatusCode >= http.StatusBadRequest && errMsg.StatusCode != clienterror.StatusClientClosedRequest {
			return errMsg.StatusCode
		}
		if status := clienterror.HTTPStatusFromError(errMsg.Error); status >= http.StatusBadRequest && status != clienterror.StatusClientClosedRequest {
			return status
		}
	}
	return 0
}
