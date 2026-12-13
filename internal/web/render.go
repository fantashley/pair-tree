package web

import (
	"html/template"
)

// pageNames are the pages: each is templates/<name>.html, parsed with
// the layout and the shared pieces.
var pageNames = []string{"projects", "project", "threads", "tree", "file", "edit", "history", "compare", "commit", "ctree", "cfile", "thread", "turn", "diff", "search", "message"}

func (s *Server) parseTemplates() error {
	funcs := template.FuncMap{
		"add": func(a, b int) int { return a + b },
	}
	base, err := template.New("layout.html").Funcs(funcs).ParseFS(assets, "templates/layout.html", "templates/parts.html")
	if err != nil {
		return err
	}
	s.pages = map[string]*template.Template{}
	for _, name := range pageNames {
		t, err := base.Clone()
		if err != nil {
			return err
		}
		if t, err = t.ParseFS(assets, "templates/"+name+".html"); err != nil {
			return err
		}
		s.pages[name] = t
	}
	return nil
}
