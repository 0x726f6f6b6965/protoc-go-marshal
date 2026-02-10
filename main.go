// The main function is the entry point of the program.
// It sets up logging, configures the usage function for command-line flags, and parses the flags.
// The program will generate a {file_name}.ext.go file based on the input files {file_name}.proto and {file_name}.go.
// The {file_name}.ext.go will contain extension methods for protobuf messages defined in {file_name}.go
// The extension methods will only be generated for messages that are rpc response messages,
// which are identified by the presence of a method named "ModifyFieldFunc" that returns a function.
// There is another input argument that specifies which fields' type to modify in the response messages.
// The supported field types are: uint64, int64, time.Time, and []uint64.
package main

import (
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log"
	"os"
	"regexp"
	"strings"
	"text/template"
)

// Config for command line arguments
type Config struct {
	GoFileName    string
	ProtoFileName string
	TargetTypes   map[string]bool
	ImportPath    string
}

// FieldInfo for field information
type FieldInfo struct {
	GoFieldName  string // Struct field name
	JSONName     string // JSON tag name
	MethodName   string // Get method name
	IsNested     bool   // whether it is a nested struct (need to recursively call)
	IsImport     bool
	ImportPrefix string
}

// MessageInfo for message information
type MessageInfo struct {
	StructName string
	Fields     []FieldInfo
}

type ImportInfo struct {
	IsImport     bool
	ImportPrefix string
	ImportPath   string
}

func Usage() {
	fmt.Fprintf(os.Stderr, "Usage of %s:\n", os.Args[0])
	fmt.Fprintf(os.Stderr, "\t%s -go_file {filename} -proto_file {filename} -types {uint64,int64,time.Time} -import {import_path}\n", os.Args[0])
	flag.PrintDefaults()
}

func main() {
	log.SetFlags(0)
	log.SetPrefix("protobuf-extension: ")
	flag.Usage = Usage

	fileName := flag.String("go_file", "", "The base filename (without extension)")
	protoFile := flag.String("proto_file", "", "The base filename (without extension)")
	typesList := flag.String("types", "uint64,int64,time.Time,[]uint64", "Comma-separated list of types to include")
	importPath := flag.String("import", "", "The interface path")
	flag.Parse()
	if os.Getenv("DEBUG") == "true" {
		exePath, err := os.Executable()
		if err != nil {
			log.Fatal(err)
		}
		paths := strings.Split(exePath, "/")
		rootPath := paths[:len(paths)-1]
		*fileName = strings.Join(append(rootPath, "example", "foo", "v1", "example.pb.go"), "/")
		*protoFile = strings.Join(append(rootPath, "example", "proto", "foo", "v1", "example.proto"), "/")
	}

	if *fileName == "" || *protoFile == "" {
		flag.Usage()
		os.Exit(1)
	}

	targetTypes := make(map[string]bool)
	for t := range strings.SplitSeq(*typesList, ",") {
		targetTypes[strings.TrimSpace(t)] = true
	}

	config := Config{
		GoFileName:    *fileName,
		ProtoFileName: *protoFile,
		TargetTypes:   targetTypes,
		ImportPath:    *importPath,
	}

	if err := run(config); err != nil {
		log.Fatal(err)
	}
}

func run(cfg Config) error {
	protoFile := cfg.ProtoFileName
	goFile := cfg.GoFileName
	outFile := strings.TrimSuffix(cfg.GoFileName, ".pb.go") + ".ext.go"

	log.Printf("Processing %s and %s...", protoFile, goFile)

	// 1. find rpc response message names as root nodes
	rootMessages, err := parseProtoForResponses(protoFile)
	if err != nil {
		return fmt.Errorf("failed to parse proto file: %w", err)
	}

	if len(rootMessages) == 0 {
		log.Println("No RPC response messages found.")
		return nil
	}
	importInfo := ImportInfo{
		IsImport: cfg.ImportPath != "",
	}
	if strings.Contains(cfg.ImportPath, ";") {
		arr := strings.Split(cfg.ImportPath, ";")
		if len(arr) == 2 {
			importInfo.ImportPath = arr[0]
			importInfo.ImportPrefix = arr[1]
		} else {
			importInfo.ImportPath = arr[0]
			sub := strings.Split(cfg.ImportPath, "/")
			importInfo.ImportPrefix = sub[len(sub)-1]
		}
	}

	// 2. parse go file and recursively find all structs that need to generate methods
	pkgName, messages, err := parseGoFileRecursively(goFile, importInfo.ImportPrefix, rootMessages, cfg.TargetTypes)
	if err != nil {
		return fmt.Errorf("failed to parse go file: %w", err)
	}

	// 3. generate output file
	return generateOutput(outFile, pkgName, importInfo, messages)
}

func parseProtoForResponses(filename string) ([]string, error) {
	content, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}

	re := regexp.MustCompile(`rpc\s+\w+\s*\([^)]*\)\s*returns\s*\(([^)]+)\)`)
	matches := re.FindAllStringSubmatch(string(content), -1)

	var roots []string
	for _, match := range matches {
		if len(match) > 1 {
			parts := strings.Split(match[1], ".")
			roots = append(roots, parts[len(parts)-1])
		}
	}
	return roots, nil
}

// StructDef for storing struct definitions in AST for easy lookup
type StructDef struct {
	Name       string
	StructType *ast.StructType
}

func parseGoFileRecursively(filename, importPrefix string, rootStructs []string, targetTypes map[string]bool) (string, []MessageInfo, error) {
	fset := token.NewFileSet()
	node, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)
	if err != nil {
		return "", nil, err
	}

	packageName := node.Name.Name

	// step A: build index, store all structs in the file into a map for easy lookup
	allStructs := make(map[string]*ast.StructType)
	ast.Inspect(node, func(n ast.Node) bool {
		typeSpec, ok := n.(*ast.TypeSpec)
		if !ok {
			return true
		}
		if st, ok := typeSpec.Type.(*ast.StructType); ok {
			allStructs[typeSpec.Name.Name] = st
		}
		return true
	})

	// step B: bfs or recursive to find all related structs
	visited := make(map[string]bool)
	var result []MessageInfo

	// queue
	queue := rootStructs

	for len(queue) > 0 {
		currentName := queue[0]
		queue = queue[1:]

		if visited[currentName] {
			continue
		}
		visited[currentName] = true

		structType, exists := allStructs[currentName]
		if !exists {
			continue
		}

		msgInfo := MessageInfo{StructName: currentName}
		hasTargetFields := false // mark if this struct needs to generate ModifyFieldFunc

		for _, field := range structType.Fields.List {
			if len(field.Names) == 0 {
				continue // ignore embedded fields
			}

			fieldName := field.Names[0].Name
			typeStr := getTypeString(field.Type)

			// logic judgment:
			// 1. is target type (uint64, Timestamp, etc.) -> generate direct assignment code
			// 2. is other struct defined in this file (and not target type) -> generate recursive call code, and add the struct to the queue
			isTarget := isTargetType(typeStr, targetTypes)
			isNestedStruct := false

			// check if it is a pointer struct (e.g., *FieldA) and exists in our allStructs
			// note: we need to exclude Timestamp because it has been processed by isTargetType
			typeStr = strings.TrimPrefix(typeStr, "*")
			typeStr = strings.TrimPrefix(typeStr, "[]")
			typeStr = strings.TrimPrefix(typeStr, "*")

			if !isTarget {
				if _, ok := allStructs[typeStr]; ok {
					isNestedStruct = true
					// add this sub struct to the queue
					queue = append(queue, typeStr)
				}
			}

			// if it is neither a target type nor a known nested struct, skip it
			if !isTarget && !isNestedStruct {
				continue
			}

			hasTargetFields = true

			// parse json name
			finalJSONName := fieldName
			if field.Tag != nil {
				tagContent := strings.ReplaceAll(field.Tag.Value, "`", "")
				jsonTag := getTagValue(tagContent, "json")
				if jsonTag != "" {
					parts := strings.Split(jsonTag, ",")
					if len(parts) > 0 && parts[0] != "" {
						finalJSONName = parts[0]
					}
				}
				pbTag := getTagValue(tagContent, "protobuf")
				if pbTag != "" {
					pbParts := strings.Split(pbTag, ",")
					for _, part := range pbParts {
						if strings.HasPrefix(part, "json=") {
							val := strings.TrimPrefix(part, "json=")
							if val != "" {
								finalJSONName = val
							}
						}
					}
				}
			}

			msgInfo.Fields = append(msgInfo.Fields, FieldInfo{
				GoFieldName:  fieldName,
				JSONName:     finalJSONName,
				MethodName:   "Get" + fieldName,
				IsNested:     isNestedStruct,
				IsImport:     importPrefix != "",
				ImportPrefix: importPrefix,
			})
		}

		// only generate code for structs that contain "target types" or "nested structures"
		if hasTargetFields {
			result = append(result, msgInfo)
		}
	}

	return packageName, result, nil
}

func getTagValue(tagString, key string) string {
	re := regexp.MustCompile(fmt.Sprintf(`%s:"([^"]+)"`, key))
	matches := re.FindStringSubmatch(tagString)
	if len(matches) > 1 {
		return matches[1]
	}
	return ""
}

func getTypeString(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return "*" + getTypeString(t.X)
	case *ast.SelectorExpr:
		return getTypeString(t.X) + "." + t.Sel.Name
	case *ast.ArrayType:
		return "[]" + getTypeString(t.Elt)
	default:
		return ""
	}
}

func isTargetType(astType string, targetTypes map[string]bool) bool {
	if targetTypes[astType] {
		return true
	}
	if targetTypes["time.Time"] {
		if strings.HasSuffix(astType, ".Timestamp") || strings.HasSuffix(astType, "*Timestamp") {
			return true
		}
	}
	return false
}

func generateOutput(filename, pkgName string, info ImportInfo, messages []MessageInfo) error {
	f, err := os.Create(filename)
	if err != nil {
		return err
	}
	defer f.Close()

	data := struct {
		PackageName  string
		Messages     []MessageInfo
		IsImport     bool
		ImportPath   string
		ImportPrefix string
	}{
		PackageName:  pkgName,
		Messages:     messages,
		IsImport:     info.IsImport,
		ImportPath:   info.ImportPath,
		ImportPrefix: info.ImportPrefix,
	}

	tmpl, err := template.New("ext").Parse(extTemplate)
	if err != nil {
		return err
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return err
	}

	w := bufio.NewWriter(f)
	w.Write(buf.Bytes())
	return w.Flush()
}
