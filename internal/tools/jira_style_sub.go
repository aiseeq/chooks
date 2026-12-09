package tools

import (
	"fmt"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// editRunsBefore правка на смещении editAt точно выполнена, когда команда
// дошла до места readAt (чтение файла тела): обе стоят в одной цепочке &&
// и правка раньше, или правка — первый вызов более раннего оператора
// верхнего уровня. Ветки, ||, циклы, фон, функции, вложенные скрипты — нет:
// правка там может не выполниться (false && sub …; curl), и файл
// проверяется как есть
func editRunsBefore(command string, editAt, readAt int) (bool, error) {
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return false, fmt.Errorf("разбор команды: %w", err)
	}
	editStmt, editLeaf := locateLeaf(file, editAt, true)
	readStmt, readLeaf := locateLeaf(file, readAt, false)
	switch {
	case editStmt < 0 || readStmt < 0:
		return false, nil
	case editStmt == readStmt:
		return editLeaf < readLeaf, nil
	default:
		return editStmt < readStmt && editLeaf == 0, nil
	}
}

// locateLeaf оператор верхнего уровня и номер звена его цепочки &&, где
// стоит смещение at. exact — at должно быть началом вызова звена (имя
// программы), а не местом внутри него (bash -c '…', подстановка); -1 —
// такого звена нет
func locateLeaf(file *syntax.File, at int, exact bool) (stmt, leaf int) {
	for si, st := range file.Stmts {
		if at < int(st.Pos().Offset()) || at >= int(st.End().Offset()) {
			continue
		}
		leaves, ok := andChain(st)
		if !ok {
			return -1, -1
		}
		for li, l := range leaves {
			if leafHas(l, at, exact) {
				return si, li
			}
		}
		return -1, -1
	}
	return -1, -1
}

// andChain звенья цепочки a && b && c; звено — вызов или конвейер вызовов.
// Другой вид оператора (||, if, цикл, подоболочка, фон, !) — не цепочка
func andChain(st *syntax.Stmt) ([]*syntax.Stmt, bool) {
	if st.Background || st.Coprocess || st.Negated {
		return nil, false
	}
	bin, isBin := st.Cmd.(*syntax.BinaryCmd)
	if !isBin || bin.Op != syntax.AndStmt {
		return []*syntax.Stmt{st}, pipelineOfCalls(st)
	}
	left, ok := andChain(bin.X)
	if !ok {
		return nil, false
	}
	right, ok := andChain(bin.Y)
	if !ok {
		return nil, false
	}
	return append(left, right...), true
}

// pipelineOfCalls оператор — простой вызов или конвейер простых вызовов
func pipelineOfCalls(st *syntax.Stmt) bool {
	switch c := st.Cmd.(type) {
	case *syntax.CallExpr:
		return true
	case *syntax.BinaryCmd:
		return (c.Op == syntax.Pipe || c.Op == syntax.PipeAll) && andFree(c.X) && andFree(c.Y)
	default:
		return false
	}
}

func andFree(st *syntax.Stmt) bool {
	return !st.Background && !st.Coprocess && !st.Negated && pipelineOfCalls(st)
}

// leafHas звено содержит место at: exact — начало одного из его вызовов
func leafHas(st *syntax.Stmt, at int, exact bool) bool {
	if !exact {
		return at >= int(st.Pos().Offset()) && at < int(st.End().Offset())
	}
	found := false
	syntax.Walk(st, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst:
			return false
		case *syntax.CallExpr:
			if len(n.Args) > 0 && int(n.Args[0].Pos().Offset()) == at {
				found = true
			}
		}
		return !found
	})
	return found
}
