import { describe, expect, it } from "vitest";
import {
  buildWorkspaceGroups,
  canonicalWorkspacePath,
  workspaceBasename,
  workspacePathKey,
} from "./workspace-groups";

describe("workspace path canonicalization", () => {
  it("strips the Windows extended-length prefix used by Codex", () => {
    expect(canonicalWorkspacePath(String.raw`\\?\C:\Users\wk_home\ai_code_dir`)).toBe(
      String.raw`C:\Users\wk_home\ai_code_dir`,
    );
    expect(canonicalWorkspacePath(String.raw`\\.\C:\Users\wk_home\ai_code_dir`)).toBe(
      String.raw`C:\Users\wk_home\ai_code_dir`,
    );
  });

  it("normalizes UNC extended paths, separators, case and trailing slashes", () => {
    expect(canonicalWorkspacePath(String.raw`\\?\UNC\server\share\dir`)).toBe(
      String.raw`\\server\share\dir`,
    );
    expect(canonicalWorkspacePath("c:/Users/wk_home/projects/")).toBe(
      String.raw`C:\Users\wk_home\projects`,
    );
    expect(canonicalWorkspacePath("C:\\")).toBe("C:\\");
  });

  it("keeps POSIX workspace paths exact while trimming trailing slashes", () => {
    expect(canonicalWorkspacePath("/home/ubuntu/projects/")).toBe("/home/ubuntu/projects");
    expect(canonicalWorkspacePath("/home/ubuntu/projects")).toBe("/home/ubuntu/projects");
    expect(canonicalWorkspacePath("(unknown)")).toBe("(unknown)");
  });

  it("keys Windows paths case-insensitively and POSIX paths exactly", () => {
    expect(workspacePathKey(String.raw`\\?\C:\Users\wk_home\ai_code_dir`)).toBe(
      workspacePathKey(String.raw`c:\users\wk_home\ai_code_dir`),
    );
    expect(workspacePathKey("/home/ubuntu/projects")).not.toBe("/Home/ubuntu/projects");
  });
});

describe("workspace grouping", () => {
  it("merges the same Windows directory across harnesses", () => {
    const groups = buildWorkspaceGroups([
      { id: "codex-1", cwd: String.raw`\\?\C:\Users\wk_home\ai_code_dir`, host: "wk-home" },
      { id: "dsh-1", cwd: String.raw`C:\Users\wk_home\ai_code_dir`, host: "wk-home" },
      { id: "claude-1", cwd: String.raw`c:/Users/wk_home/ai_code_dir/`, host: "wk-home" },
    ]);
    expect(groups).toHaveLength(1);
    expect(groups[0]?.path).toBe(String.raw`C:\Users\wk_home\ai_code_dir`);
    expect(groups[0]?.title).toBe("ai_code_dir · wk-home");
    expect(groups[0]?.sessionIds).toEqual(["codex-1", "dsh-1", "claude-1"]);
  });

  it("labels the host on every workspace, including distinct directories with the same basename", () => {
    const groups = buildWorkspaceGroups([
      { id: "server-project", cwd: "/home/ubuntu/projects", host: "wk-2c2g-gg" },
      { id: "windows-project", cwd: String.raw`C:\Users\wk_home\projects`, host: "wk-home" },
    ]);
    expect(groups).toHaveLength(2);
    expect(groups.map((group) => group.title)).toEqual([
      "projects · wk-2c2g-gg",
      "projects · wk-home",
    ]);
  });

  it("labels the host even when no other directory shares the basename", () => {
    const groups = buildWorkspaceGroups([
      { id: "dsh-1", cwd: "/home/ubuntu/projects", host: "wk-2c2g-gg" },
      { id: "dsh-2", cwd: "/home/ubuntu", host: "wk-2c2g-gg" },
    ]);
    expect(groups.map((group) => group.title)).toEqual([
      "ubuntu · wk-2c2g-gg",
      "projects · wk-2c2g-gg",
    ]);
    expect(workspaceBasename("/home/ubuntu/projects")).toBe("projects");
  });

  it("lists each host on a workspace path shared by multiple machines", () => {
    const groups = buildWorkspaceGroups([
      { id: "a", cwd: "/home/ubuntu/projects", host: "wk-2c2g-gg" },
      { id: "b", cwd: "/home/ubuntu/projects", host: "wk-home" },
    ]);
    expect(groups).toHaveLength(1);
    expect(groups[0]?.title).toBe("projects · wk-2c2g-gg, wk-home");
  });
});
