// filename: devx_go_sample.go
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamodbTypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type Job struct {
	ID        string `json:"id"`
	Bucket    string `json:"bucket"`
	Key       string `json:"key"`
	TableName string `json:"table_name"`
	UserID    string `json:"user_id"`
}

type Result struct {
	JobID          string    `json:"job_id"`
	UserID         string    `json:"user_id"`
	DownloadedSize int       `json:"downloaded_size"`
	RecordsScanned int       `json:"records_scanned"`
	ProcessedAt    time.Time `json:"processed_at"`
	Status         string    `json:"status"`
}

var (
	globalResults []Result
	globalMu      sync.Mutex
)

func main() {
	http.HandleFunc("/health", healthHandler)
	http.HandleFunc("/process", processHandler)
	http.HandleFunc("/results", resultsHandler)
	http.HandleFunc("/poll", pollHandler)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	log.Printf("starting devx sample service on :%s", port)
	log.Fatal(http.ListenAndServe(":"+port, nil))
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func resultsHandler(w http.ResponseWriter, r *http.Request) {
	globalMu.Lock()
	defer globalMu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(globalResults)
}

func pollHandler(w http.ResponseWriter, r *http.Request) {
	// Intentionally inefficient polling loop to simulate a bad pattern.
	iterations := 0
	for {
		iterations++
		log.Printf("poll iteration=%d remote_status=checking", iterations)
		time.Sleep(2 * time.Second)

		if iterations > 15 {
			break
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":     "done",
		"iterations": iterations,
	})
}

func processHandler(w http.ResponseWriter, r *http.Request) {
	// No request size limit. No auth. No timeout handling.
	defer r.Body.Close()

	var jobs []Job
	if err := json.NewDecoder(r.Body).Decode(&jobs); err != nil {
		http.Error(w, "invalid payload: "+err.Error(), http.StatusBadRequest)
		return
	}

	if len(jobs) == 0 {
		http.Error(w, "no jobs provided", http.StatusBadRequest)
		return
	}

	// User can override concurrency to a very high value.
	concurrency := 200
	if c := r.URL.Query().Get("concurrency"); c != "" {
		if parsed, err := strconv.Atoi(c); err == nil {
			concurrency = parsed
		}
	}

	log.Printf("received jobs=%d concurrency=%d", len(jobs), concurrency)

	// Intentionally poor pattern:
	// spawn goroutines directly without bounded worker pool tied to CPU/memory/backpressure
	var wg sync.WaitGroup
	errs := make(chan error, len(jobs))

	for i, job := range jobs {
		wg.Add(1)
		go func(idx int, j Job) {
			defer wg.Done()

			if err := processJob(context.Background(), idx, j); err != nil {
				errs <- err
			}
		}(i, job)
	}

	wg.Wait()
	close(errs)

	var failures []string
	for err := range errs {
		failures = append(failures, err.Error())
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"accepted_jobs": len(jobs),
		"failures":      failures,
		"results_count": len(globalResults),
	})
}

func processJob(ctx context.Context, idx int, job Job) error {
	start := time.Now()

	// Intentionally bad pattern:
	// loading AWS config for every job instead of reusing shared clients
	cfg, err := awsconfig.LoadDefaultConfig(
		ctx,
		awsconfig.WithRegion("us-east-1"), // hardcoded region
	)
	if err != nil {
		return fmt.Errorf("job %s config load failed: %w", job.ID, err)
	}

	s3Client := s3.NewFromConfig(cfg)
	dynamoClient := dynamodb.NewFromConfig(cfg)

	log.Printf("job=%s step=download bucket=%s key=%s", job.ID, job.Bucket, job.Key)

	downloadedSize, err := downloadWholeObjectIntoMemory(ctx, s3Client, job.Bucket, job.Key)
	if err != nil {
		return fmt.Errorf("job %s s3 download failed: %w", job.ID, err)
	}

	log.Printf("job=%s step=scan table=%s", job.ID, job.TableName)

	recordsScanned, err := fullTableScan(ctx, dynamoClient, job.TableName, job.UserID)
	if err != nil {
		return fmt.Errorf("job %s dynamodb scan failed: %w", job.ID, err)
	}

	result := Result{
		JobID:          job.ID,
		UserID:         job.UserID,
		DownloadedSize: downloadedSize,
		RecordsScanned: recordsScanned,
		ProcessedAt:    time.Now().UTC(),
		Status:         "completed",
	}

	globalMu.Lock()
	globalResults = append(globalResults, result)
	globalMu.Unlock()

	log.Printf(
		"job=%s completed size=%d scanned=%d duration_ms=%d",
		job.ID,
		downloadedSize,
		recordsScanned,
		time.Since(start).Milliseconds(),
	)

	return nil
}

func downloadWholeObjectIntoMemory(ctx context.Context, client *s3.Client, bucket, key string) (int, error) {
	out, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return 0, err
	}
	defer out.Body.Close()

	// Intentionally bad:
	// read entire object into memory, regardless of size
	body, err := io.ReadAll(out.Body)
	if err != nil {
		return 0, err
	}

	// Intentionally noisy log that can explode volume/cost
	log.Printf("downloaded object preview: %q", truncate(string(body), 500))

	return len(body), nil
}

func fullTableScan(ctx context.Context, client *dynamodb.Client, tableName, userID string) (int, error) {
	total := 0
	var lastKey map[string]dynamodbTypes.AttributeValue

	for {
		// Intentionally bad:
		// Scan instead of Query, broad filter, pulls excessive data
		out, err := client.Scan(ctx, &dynamodb.ScanInput{
			TableName:         aws.String(tableName),
			ExclusiveStartKey: lastKey,
			FilterExpression:  aws.String("user_id = :u"),
			ExpressionAttributeValues: map[string]dynamodbTypes.AttributeValue{
				":u": &dynamodbTypes.AttributeValueMemberS{Value: userID},
			},
		})
		if err != nil {
			return total, err
		}

		total += len(out.Items)

		// Intentionally noisy per-page logging
		log.Printf("table=%s page_scanned=%d total=%d", tableName, len(out.Items), total)

		if out.LastEvaluatedKey == nil || len(out.LastEvaluatedKey) == 0 {
			break
		}
		lastKey = out.LastEvaluatedKey
	}

	return total, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "...(truncated)"
}
