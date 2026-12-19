package fileops

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Scan 分批统计 root 下的目录项，不排序、不跟随符号链接。到达上限时
// 返回错误，调用方不能把部分结果当成完整的容量。支持 SkipDir 和 SkipAll。
func Scan(ctx context.Context, root *os.Root, limit int, visit func(string, fs.DirEntry) error) error {
	var walk func(string, int) error
	walk = func(dir string, depth int) error {
		if depth > 128 {
			return fmt.Errorf("统计目录超过 128 层")
		}
		f, err := OpenDir(root, dir)
		if err != nil {
			return err
		}
		defer f.Close()
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			entries, err := f.ReadDir(min(256, limit+1))
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				if limit == 0 {
					return fmt.Errorf("目录项过多，未统计完")
				}
				limit--
				name := filepath.Join(dir, entry.Name())
				if err := visit(name, entry); err == fs.SkipDir {
					continue
				} else if err != nil {
					return err
				}
				if entry.IsDir() {
					if err := walk(name, depth+1); err != nil {
						return err
					}
				}
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
	if err := walk(".", 0); err != fs.SkipAll {
		return err
	}
	return nil
}
