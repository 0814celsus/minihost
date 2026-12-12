package manifest

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// Kinds of reports.
const (
	Quarto    = "quarto"
	RMarkdown = "rmarkdown"
	Jupyter   = "jupyter"
	Marimo    = "marimo"
)

var (
	docKinds   = map[string]string{"": Quarto, ".qmd": Quarto, ".md": Quarto, ".rmd": RMarkdown, ".ipynb": Jupyter, ".py": Marimo}
	kindLabels = map[string]string{Quarto: "Quarto", RMarkdown: "R Markdown", Jupyter: "Jupyter", Marimo: "marimo"}
	notSlugRE  = regexp.MustCompile(`[^a-z0-9]+`)
)

// Doc is a [[docs]] entry: a report.
type Doc struct {
	Path           string `json:"path"`
	RenderOnDeploy bool   `json:"render_on_deploy"`
}

// split separates a path into everything before the extension and the
// extension. A leading dot doesn't start an extension (".hidden" has none).
func split(p string) (stem, ext string) {
	base := path.Base(p)
	i := strings.LastIndexByte(base, '.')
	if i <= 0 || i == len(base)-1 {
		return p, ""
	}
	ext = base[i:]
	return strings.TrimSuffix(p, ext), ext
}

// IsDir reports whether the path names a Quarto project directory.
func (d Doc) IsDir() bool {
	_, ext := split(d.Path)
	return ext == ""
}

// Kind is the report type, from the file extension.
func (d Doc) Kind() (string, error) {
	_, ext := split(d.Path)
	kind, ok := docKinds[strings.ToLower(ext)]
	if !ok {
		return "", fmt.Errorf("unsupported report type '%s'", ext)
	}
	return kind, nil
}

// KindLabel is the report type for people.
func (d Doc) KindLabel() string {
	kind, _ := d.Kind()
	return kindLabels[kind]
}

// Slug is the report's folder inside a release and under /docs/<project>/.
func (d Doc) Slug() string {
	stem, _ := split(d.Path)
	if s := strings.Trim(notSlugRE.ReplaceAllString(strings.ToLower(stem), "-"), "-"); s != "" {
		return s
	}
	return "doc"
}

// EntryFile is the HTML page a render produces, relative to the report's folder.
func (d Doc) EntryFile() string {
	stem, ext := split(path.Base(d.Path))
	if ext == "" {
		return "index.html"
	}
	return stem + ".html"
}
