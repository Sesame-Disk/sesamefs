package v2

import (
	"log"
	"net/http"
	"time"

	"github.com/Sesame-Disk/sesamefs/internal/config"
	"github.com/Sesame-Disk/sesamefs/internal/db"
	"github.com/Sesame-Disk/sesamefs/internal/middleware"
	"github.com/Sesame-Disk/sesamefs/internal/models"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// RestoreHandler handles Glacier restore-related API requests
type RestoreHandler struct {
	db             *db.DB
	config         *config.Config
	permMiddleware *middleware.PermissionMiddleware
}

// RegisterRestoreRoutes registers restore routes
func RegisterRestoreRoutes(rg *gin.RouterGroup, database *db.DB, cfg *config.Config, permMiddleware *middleware.PermissionMiddleware) {
	h := &RestoreHandler{db: database, config: cfg, permMiddleware: permMiddleware}
	read := h.requireRestoreAccess(middleware.PermissionR)
	write := h.requireRestoreAccess(middleware.PermissionRW)

	// Restore operations on files
	rg.POST("/repos/:repo_id/file/restore", write, h.InitiateRestore)
	rg.GET("/repos/:repo_id/file/restore-status", read, h.GetRestoreStatus)
	rg.GET("/repos/:repo_id/restore-jobs/:job_id", read, h.GetRestoreJob)

	// List all restore jobs
	rg.GET("/restore-jobs", h.ListRestoreJobs)
}

// requireRestoreAccess checks the caller's access to the library, within the
// limits of the credential. It answers the same for libraries that do not exist.
func (h *RestoreHandler) requireRestoreAccess(required middleware.LibraryPermission) gin.HandlerFunc {
	return func(c *gin.Context) {
		repoUUID, err := uuid.Parse(c.Param("repo_id"))
		if err != nil {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid repo_id"})
			return
		}
		allowed, err := h.permMiddleware.HasLibraryAccessCtx(c, c.GetString("org_id"), c.GetString("user_id"), repoUUID.String(), required)
		if err != nil {
			log.Printf("[restore] Failed to check permissions for library %s: %v", repoUUID, err)
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "failed to check permissions"})
			return
		}
		if !allowed {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "you do not have permission to access restore jobs in this library"})
			return
		}
		c.Next()
	}
}

// InitiateRestoreRequest represents the request for initiating a restore
type InitiateRestoreRequest struct {
	Path string `json:"path" form:"path" binding:"required"`
}

// InitiateRestore initiates a restore job for a file in cold storage
func (h *RestoreHandler) InitiateRestore(c *gin.Context) {
	repoID := c.Param("repo_id")

	var req InitiateRestoreRequest
	if err := c.ShouldBind(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	orgID := c.GetString("org_id")

	repoUUID, _ := uuid.Parse(repoID)
	orgUUID, _ := uuid.Parse(orgID)
	newJobID := uuid.New()

	// TODO: Get file info and check if it's in cold storage
	// TODO: Get block IDs for the file
	// TODO: Initiate Glacier restore job

	// For now, create a placeholder restore job
	job := models.RestoreJob{
		JobID:       newJobID,
		OrgID:       orgUUID,
		LibraryID:   repoUUID,
		BlockIDs:    []string{}, // TODO: populate from file
		Status:      "pending",
		RequestedAt: time.Now(),
	}

	// Insert into database (use strings for UUIDs)
	if err := h.db.Session().Query(`
		INSERT INTO restore_jobs (
			org_id, job_id, library_id, block_ids, status, requested_at
		) VALUES (?, ?, ?, ?, ?, ?)
	`, orgID, newJobID.String(), repoID, job.BlockIDs, job.Status, job.RequestedAt,
	).Exec(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create restore job"})
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"job_id":  job.JobID.String(),
		"status":  job.Status,
		"message": "Restore job initiated. This may take several hours for Glacier storage.",
	})
}

// GetRestoreStatus returns the status of a restore operation for a file
func (h *RestoreHandler) GetRestoreStatus(c *gin.Context) {
	repoID := c.Param("repo_id")
	filePath := c.Query("p")

	if filePath == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "path is required"})
		return
	}

	orgID := c.GetString("org_id")

	// Find the most recent restore job for this file (use strings for UUIDs)
	// NOTE: library_id is now part of clustering key, no ALLOW FILTERING needed
	iter := h.db.Session().Query(`
		SELECT job_id, status, requested_at, completed_at
		FROM restore_jobs
		WHERE org_id = ? AND library_id = ?
	`, orgID, repoID).Iter()

	var latestJobID, latestStatus string
	var latestRequestedAt time.Time
	var latestCompletedAt *time.Time
	var found bool

	var jobID, status string
	var requestedAt time.Time
	var completedAt *time.Time

	for iter.Scan(&jobID, &status, &requestedAt, &completedAt) {
		if !found || requestedAt.After(latestRequestedAt) {
			latestJobID = jobID
			latestStatus = status
			latestRequestedAt = requestedAt
			latestCompletedAt = completedAt
			found = true
		}
	}
	iter.Close()

	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "no restore job found for this file"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"job_id":       latestJobID,
		"status":       latestStatus,
		"requested_at": latestRequestedAt,
		"completed_at": latestCompletedAt,
	})
}

// ListRestoreJobs returns the restore jobs of the libraries the caller can read
func (h *RestoreHandler) ListRestoreJobs(c *gin.Context) {
	orgID := c.GetString("org_id")
	orgUUID, _ := uuid.Parse(orgID)

	iter := h.db.Session().Query(`
		SELECT job_id, library_id, status, requested_at, completed_at, expires_at
		FROM restore_jobs WHERE org_id = ?
	`, orgID).Iter()

	var jobs []models.RestoreJob
	var jobID, libID, status string
	var requestedAt time.Time
	var completedAt, expiresAt *time.Time

	for iter.Scan(
		&jobID, &libID, &status,
		&requestedAt, &completedAt, &expiresAt,
	) {
		jobUUID, _ := uuid.Parse(jobID)
		libUUID, _ := uuid.Parse(libID)
		jobs = append(jobs, models.RestoreJob{
			JobID:       jobUUID,
			OrgID:       orgUUID,
			LibraryID:   libUUID,
			Status:      status,
			RequestedAt: requestedAt,
			CompletedAt: completedAt,
			ExpiresAt:   expiresAt,
		})
	}

	if err := iter.Close(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list restore jobs"})
		return
	}

	visible := []models.RestoreJob{}
	readable := make(map[uuid.UUID]bool)
	for _, job := range jobs {
		allowed, checked := readable[job.LibraryID]
		if !checked {
			var err error
			allowed, err = h.permMiddleware.HasLibraryAccessCtx(c, orgID, c.GetString("user_id"), job.LibraryID.String(), middleware.PermissionR)
			if err != nil {
				log.Printf("[restore] Failed to check permissions for library %s: %v", job.LibraryID, err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to check permissions"})
				return
			}
			readable[job.LibraryID] = allowed
		}
		if allowed {
			visible = append(visible, job)
		}
	}

	c.JSON(http.StatusOK, visible)
}

// GetRestoreJob returns a specific restore job
func (h *RestoreHandler) GetRestoreJob(c *gin.Context) {
	repoID := c.Param("repo_id")
	jobIDParam := c.Param("job_id")
	orgID := c.GetString("org_id")

	if _, err := uuid.Parse(repoID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid repo_id"})
		return
	}

	if _, err := uuid.Parse(jobIDParam); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid job_id"})
		return
	}

	orgUUID, _ := uuid.Parse(orgID)

	var jobID, libID, glacierJobID, status string
	var blockIDs []string
	var requestedAt time.Time
	var completedAt, expiresAt *time.Time

	if err := h.db.Session().Query(`
		SELECT job_id, library_id, block_ids, glacier_job_id, status,
			   requested_at, completed_at, expires_at
		FROM restore_jobs WHERE org_id = ? AND library_id = ? AND job_id = ?
	`, orgID, repoID, jobIDParam).Scan(
		&jobID, &libID, &blockIDs, &glacierJobID,
		&status, &requestedAt, &completedAt, &expiresAt,
	); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "restore job not found"})
		return
	}

	jobUUID, _ := uuid.Parse(jobID)
	libUUID, _ := uuid.Parse(libID)

	job := models.RestoreJob{
		JobID:        jobUUID,
		OrgID:        orgUUID,
		LibraryID:    libUUID,
		BlockIDs:     blockIDs,
		GlacierJobID: glacierJobID,
		Status:       status,
		RequestedAt:  requestedAt,
		CompletedAt:  completedAt,
		ExpiresAt:    expiresAt,
	}

	c.JSON(http.StatusOK, job)
}
