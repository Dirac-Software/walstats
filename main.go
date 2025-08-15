package main

import (
	"bufio"
	"context"
	"database/sql"
	"database/sql/driver"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/marcboeker/go-duckdb"
)

// WALRecord represents a parsed WAL record from pg_waldump output
type WALRecord struct {
	LSN         string
	PrevLSN     string
	XID         int64
	ResourceMgr string
	RecordType  string
	Length      int
	TotalLength int
	Description string
	Timestamp   *time.Time
	// Relation information
	Database    *int
	Tablespace  *int
	Relfilenode *int
	BlockNumber *int
	ForkName    *string
}

// Parser handles parsing of pg_waldump output using a state machine
type Parser struct {
	// Pre-compiled patterns for relation and block parsing only
	relPattern *regexp.Regexp
	blkPattern *regexp.Regexp
}

// NewParser creates a new parser instance
func NewParser() *Parser {
	return &Parser{
		relPattern: regexp.MustCompile(`rel\s+(\d+)/(\d+)/(\d+)(?:\s+(\w+))?`),
		blkPattern: regexp.MustCompile(`blk\s+(\d+)`),
	}
}

// ParseLine parses a single line from pg_waldump output using a state machine
func (p *Parser) ParseLine(line string) (*WALRecord, error) {
	// Skip empty lines
	if len(line) == 0 || (len(line) == 1 && line[0] == '\n') {
		return nil, nil
	}

	// Quick check for rmgr prefix
	if len(line) < 5 || !strings.HasPrefix(line, "rmgr:") {
		return nil, nil
	}

	record := &WALRecord{}
	i := 5 // Start after "rmgr:"

	// Skip whitespace
	for i < len(line) && line[i] == ' ' {
		i++
	}

	// Parse resource manager
	start := i
	for i < len(line) && line[i] != ' ' {
		i++
	}
	if i == start {
		return nil, nil
	}
	record.ResourceMgr = line[start:i]

	// Find "len (rec/tot):"
	for i < len(line)-14 && line[i:i+14] != " len (rec/tot)" {
		i++
	}
	if i >= len(line)-14 {
		return nil, nil
	}
	i += 16 // Skip past ": "

	// Parse record length
	for i < len(line) && line[i] == ' ' {
		i++
	}
	start = i
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if start < i {
		record.Length, _ = strconv.Atoi(line[start:i])
	}

	// Skip "/"
	if i < len(line) && line[i] == '/' {
		i++
	}

	// Parse total length
	for i < len(line) && line[i] == ' ' {
		i++
	}
	start = i
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if start < i {
		record.TotalLength, _ = strconv.Atoi(line[start:i])
	}

	// Find "tx:"
	for i < len(line)-3 && line[i:i+3] != "tx:" {
		i++
	}
	if i >= len(line)-3 {
		return nil, nil
	}
	i += 3

	// Parse transaction ID
	for i < len(line) && line[i] == ' ' {
		i++
	}
	start = i
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if start < i {
		record.XID, _ = strconv.ParseInt(line[start:i], 10, 64)
	}

	// Find "lsn:"
	for i < len(line)-4 && line[i:i+4] != "lsn:" {
		i++
	}
	if i >= len(line)-4 {
		return nil, nil
	}
	i += 4

	// Parse LSN
	for i < len(line) && line[i] == ' ' {
		i++
	}
	start = i
	for i < len(line) && (line[i] >= '0' && line[i] <= '9' || line[i] >= 'A' && line[i] <= 'F' || line[i] == '/') {
		i++
	}
	record.LSN = line[start:i]

	// Find "prev"
	for i < len(line)-4 && line[i:i+4] != "prev" {
		i++
	}
	if i >= len(line)-4 {
		return nil, nil
	}
	i += 4

	// Parse prev LSN
	for i < len(line) && line[i] == ' ' {
		i++
	}
	start = i
	for i < len(line) && (line[i] >= '0' && line[i] <= '9' || line[i] >= 'A' && line[i] <= 'F' || line[i] == '/') {
		i++
	}
	record.PrevLSN = line[start:i]

	// Find "desc:"
	descIdx := strings.Index(line, "desc:")
	if descIdx != -1 {
		descStart := descIdx + 5
		for descStart < len(line) && line[descStart] == ' ' {
			descStart++
		}
		if descStart < len(line) {
			record.Description = strings.TrimSpace(line[descStart:])
			
			// Parse record type from description
			if spaceIdx := strings.IndexByte(record.Description, ' '); spaceIdx > 0 {
				record.RecordType = record.Description[:spaceIdx]
			} else if len(record.Description) > 0 {
				record.RecordType = record.Description
			}
			
			// Parse relation information (still use regex for complex pattern)
			relMatches := p.relPattern.FindStringSubmatch(record.Description)
			if relMatches != nil {
				if ts, err := strconv.Atoi(relMatches[1]); err == nil {
					record.Tablespace = &ts
				}
				if db, err := strconv.Atoi(relMatches[2]); err == nil {
					record.Database = &db
				}
				if rel, err := strconv.Atoi(relMatches[3]); err == nil {
					record.Relfilenode = &rel
				}
				if len(relMatches) > 4 && relMatches[4] != "" {
					fork := relMatches[4]
					record.ForkName = &fork
				}
			}
			
			// Parse block number
			blkMatches := p.blkPattern.FindStringSubmatch(record.Description)
			if blkMatches != nil {
				if blk, err := strconv.Atoi(blkMatches[1]); err == nil {
					record.BlockNumber = &blk
				}
			}
		}
	}

	return record, nil
}

// DuckDBWriter handles writing records to DuckDB using the Appender API
type DuckDBWriter struct {
	connector *duckdb.Connector
	db        *sql.DB
	conn      driver.Conn
	appender  *duckdb.Appender
	batchSize int
	records   int
}

// NewDuckDBWriter creates a new DuckDB writer
func NewDuckDBWriter(dbPath string, batchSize int) (*DuckDBWriter, error) {
	connector, err := duckdb.NewConnector(dbPath, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create DuckDB connector: %w", err)
	}

	db := sql.OpenDB(connector)
	
	// Get the underlying driver connection for the appender
	conn, err := connector.Connect(nil)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to get driver connection: %w", err)
	}

	writer := &DuckDBWriter{
		connector: connector,
		db:        db,
		conn:      conn,
		batchSize: batchSize,
		records:   0,
	}

	if err := writer.createTable(); err != nil {
		conn.Close()
		db.Close()
		return nil, err
	}

	if err := writer.createAppender(); err != nil {
		conn.Close()
		db.Close()
		return nil, err
	}

	return writer, nil
}

// createTable creates the WAL records table
func (w *DuckDBWriter) createTable() error {
	query := `
	CREATE TABLE IF NOT EXISTS wal_records (
		lsn VARCHAR PRIMARY KEY,
		prev_lsn VARCHAR,
		xid BIGINT,
		resource_mgr VARCHAR,
		record_type VARCHAR,
		length INTEGER,
		total_length INTEGER,
		description TEXT,
		timestamp TIMESTAMP,
		database INTEGER,
		tablespace INTEGER,
		relfilenode INTEGER,
		block_number INTEGER,
		fork_name VARCHAR,
		inserted_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
	)
	`
	_, err := w.db.Exec(query)
	if err != nil {
		return fmt.Errorf("failed to create table: %w", err)
	}
	return nil
}

// createAppender creates a new appender for the wal_records table
func (w *DuckDBWriter) createAppender() error {
	var err error
	w.appender, err = duckdb.NewAppenderFromConn(w.conn, "", "wal_records")
	if err != nil {
		return fmt.Errorf("failed to create appender: %w", err)
	}
	return nil
}

// AddRecord adds a record using the appender
func (w *DuckDBWriter) AddRecord(record *WALRecord) error {
	// Convert pointers to interface{} for proper nil handling
	var timestamp, database, tablespace, relfilenode, blockNumber, forkName interface{}
	
	if record.Timestamp != nil {
		timestamp = *record.Timestamp
	}
	if record.Database != nil {
		database = int32(*record.Database)
	}
	if record.Tablespace != nil {
		tablespace = int32(*record.Tablespace)
	}
	if record.Relfilenode != nil {
		relfilenode = int32(*record.Relfilenode)
	}
	if record.BlockNumber != nil {
		blockNumber = int32(*record.BlockNumber)
	}
	if record.ForkName != nil {
		forkName = *record.ForkName
	}
	
	err := w.appender.AppendRow(
		record.LSN,
		record.PrevLSN,
		record.XID,
		record.ResourceMgr,
		record.RecordType,
		int32(record.Length),
		int32(record.TotalLength),
		record.Description,
		timestamp,
		database,
		tablespace,
		relfilenode,
		blockNumber,
		forkName,
		nil, // inserted_at will use DEFAULT
	)
	if err != nil {
		return fmt.Errorf("failed to append record: %w", err)
	}
	
	w.records++
	
	if w.records >= w.batchSize {
		return w.Flush()
	}
	
	return nil
}

// Flush commits all pending records to the database
func (w *DuckDBWriter) Flush() error {
	if w.records == 0 {
		return nil
	}

	if err := w.appender.Flush(); err != nil {
		return fmt.Errorf("failed to flush appender: %w", err)
	}

	w.records = 0
	return nil
}

// Close closes the appender and database connection
func (w *DuckDBWriter) Close() error {
	if err := w.Flush(); err != nil {
		return err
	}
	
	if w.appender != nil {
		if err := w.appender.Close(); err != nil {
			return fmt.Errorf("failed to close appender: %w", err)
		}
	}
	
	if w.conn != nil {
		w.conn.Close()
	}
	
	if w.db != nil {
		return w.db.Close()
	}
	
	return nil
}

// LineChunk represents a batch of lines to process
type LineChunk struct {
	lines      []string
	startIndex int
}

// ProcessResult contains parsed records and metadata
type ProcessResult struct {
	records    []*WALRecord
	lineCount  int
	errorCount int
}

// ProcessWALDumpParallel processes pg_waldump output using parallel workers
func ProcessWALDumpParallel(reader io.Reader, writer *DuckDBWriter, numWorkers int) error {
	if numWorkers <= 0 {
		numWorkers = runtime.NumCPU()
	}
	
	log.Printf("Using %d parallel workers", numWorkers)
	
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	
	// Channels for pipeline
	lineChunks := make(chan LineChunk, numWorkers*2)
	results := make(chan ProcessResult, numWorkers*2)
	
	// Error channel
	errs := make(chan error, numWorkers+2)
	
	// Stats
	var totalLines int64
	var totalRecords int64
	var totalErrors int64
	
	// Start reader goroutine
	var readerWg sync.WaitGroup
	readerWg.Add(1)
	go func() {
		defer readerWg.Done()
		defer close(lineChunks)
		
		scanner := bufio.NewScanner(reader)
		const chunkSize = 1000
		chunk := make([]string, 0, chunkSize)
		lineIndex := 0
		
		for scanner.Scan() {
			select {
			case <-ctx.Done():
				return
			default:
			}
			
			chunk = append(chunk, scanner.Text())
			atomic.AddInt64(&totalLines, 1)
			
			if len(chunk) >= chunkSize {
				select {
				case lineChunks <- LineChunk{lines: chunk, startIndex: lineIndex}:
					chunk = make([]string, 0, chunkSize)
					lineIndex += chunkSize
				case <-ctx.Done():
					return
				}
			}
		}
		
		if len(chunk) > 0 {
			select {
			case lineChunks <- LineChunk{lines: chunk, startIndex: lineIndex}:
			case <-ctx.Done():
				return
			}
		}
		
		if err := scanner.Err(); err != nil {
			errs <- fmt.Errorf("error reading input: %w", err)
		}
	}()
	
	// Start parser workers
	var parserWg sync.WaitGroup
	for i := 0; i < numWorkers; i++ {
		parserWg.Add(1)
		go func(workerID int) {
			defer parserWg.Done()
			parser := NewParser()
			
			for chunk := range lineChunks {
				select {
				case <-ctx.Done():
					return
				default:
				}
				
				result := ProcessResult{
					records:   make([]*WALRecord, 0, len(chunk.lines)),
					lineCount: len(chunk.lines),
				}
				
				for i, line := range chunk.lines {
					record, err := parser.ParseLine(line)
					if err != nil {
						log.Printf("Worker %d: warning: failed to parse line %d: %v", 
							workerID, chunk.startIndex+i+1, err)
						result.errorCount++
						continue
					}
					
					if record != nil {
						result.records = append(result.records, record)
					}
				}
				
				select {
				case results <- result:
				case <-ctx.Done():
					return
				}
			}
		}(i)
	}
	
	// Start writer goroutine
	var writerWg sync.WaitGroup
	writerWg.Add(1)
	go func() {
		defer writerWg.Done()
		
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		
		for {
			select {
			case result, ok := <-results:
				if !ok {
					return
				}
				
				for _, record := range result.records {
					if err := writer.AddRecord(record); err != nil {
						errs <- fmt.Errorf("failed to write record: %w", err)
						cancel()
						return
					}
					atomic.AddInt64(&totalRecords, 1)
				}
				
				if result.errorCount > 0 {
					atomic.AddInt64(&totalErrors, int64(result.errorCount))
				}
				
			case <-ticker.C:
				records := atomic.LoadInt64(&totalRecords)
				lines := atomic.LoadInt64(&totalLines)
				errors := atomic.LoadInt64(&totalErrors)
				log.Printf("Progress: %d records from %d lines (errors: %d)", 
					records, lines, errors)
				
			case <-ctx.Done():
				return
			}
		}
	}()
	
	// Wait for reader to finish
	readerWg.Wait()
	
	// Wait for parsers to finish
	go func() {
		parserWg.Wait()
		close(results)
	}()
	
	// Wait for writer to finish
	writerWg.Wait()
	
	// Check for errors
	select {
	case err := <-errs:
		return err
	default:
	}
	
	// Flush remaining records
	if err := writer.Flush(); err != nil {
		return fmt.Errorf("failed to flush final batch: %w", err)
	}
	
	log.Printf("Successfully processed %d records from %d lines (errors: %d)", 
		totalRecords, totalLines, totalErrors)
	return nil
}

// ProcessWALDump processes pg_waldump output (single-threaded fallback)
func ProcessWALDump(reader io.Reader, writer *DuckDBWriter) error {
	return ProcessWALDumpParallel(reader, writer, 1)
}

func main() {
	var (
		inputFile  string
		outputDB   string
		batchSize  int
		numWorkers int
		showHelp   bool
	)
	
	flag.StringVar(&inputFile, "input", "-", "Input file containing pg_waldump output (- for stdin)")
	flag.StringVar(&outputDB, "output", "waldump.duckdb", "Output DuckDB database file")
	flag.IntVar(&batchSize, "batch-size", 1000, "Number of records to batch before writing")
	flag.IntVar(&numWorkers, "workers", 0, "Number of parallel workers (0 = number of CPU cores)")
	flag.BoolVar(&showHelp, "help", false, "Show help message")
	
	flag.Parse()
	
	if showHelp {
		fmt.Fprintf(os.Stderr, "WAL Statistics Analyzer - Convert pg_waldump output to DuckDB\n\n")
		fmt.Fprintf(os.Stderr, "Usage: %s [OPTIONS]\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "Options:\n")
		flag.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\nExample:\n")
		fmt.Fprintf(os.Stderr, "  pg_waldump /path/to/wal/file | %s -output wal.duckdb\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  %s -input waldump.txt -output wal.duckdb\n", os.Args[0])
		os.Exit(0)
	}
	
	// Open input
	var reader io.Reader
	if inputFile == "-" {
		reader = os.Stdin
		log.Println("Reading from stdin...")
	} else {
		file, err := os.Open(inputFile)
		if err != nil {
			log.Fatalf("Failed to open input file: %v", err)
		}
		defer file.Close()
		reader = file
		log.Printf("Reading from file: %s", inputFile)
	}
	
	// Create DuckDB writer
	writer, err := NewDuckDBWriter(outputDB, batchSize)
	if err != nil {
		log.Fatalf("Failed to create DuckDB writer: %v", err)
	}
	defer writer.Close()
	
	log.Printf("Writing to DuckDB: %s", outputDB)
	log.Printf("Batch size: %d", batchSize)
	
	// Process the WAL dump with parallel workers
	if err := ProcessWALDumpParallel(reader, writer, numWorkers); err != nil {
		log.Fatalf("Failed to process WAL dump: %v", err)
	}
	
	log.Println("Processing complete!")
}