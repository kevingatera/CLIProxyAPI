package management

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// SetAuthManager runs when the service swaps its auth manager, while capacity requests are served.
// Both capacity endpoints must read the manager under the handler's lock; run with -race.
func TestCapacityEndpointsReadAuthManagerUnderLock(t *testing.T) {
	h := newModelsHandler(coreauth.NewManager(nil, nil, nil), nil)
	router := gin.New()
	router.GET("/capacity/v1/collect", h.CollectAllowances)
	router.GET("/capacity/v1/models", h.CollectModelCapacity)

	var wg sync.WaitGroup
	for _, path := range []string{"/capacity/v1/collect", "/capacity/v1/models"} {
		wg.Add(1)
		go func(path string) {
			defer wg.Done()
			for range 20 {
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.Header.Set("Authorization", "Bearer "+modelsTestKey)
				router.ServeHTTP(httptest.NewRecorder(), r)
			}
		}(path)
	}
	for range 20 {
		h.SetAuthManager(coreauth.NewManager(nil, nil, nil))
	}
	wg.Wait()
}
