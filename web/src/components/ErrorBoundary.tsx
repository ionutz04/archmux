// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { Component, type ErrorInfo, type ReactNode } from "react";
import { Alert, Button, Code, Stack } from "@mantine/core";

/** Keeps a crashing view from blanking the whole UI; `resetKey` (the route) clears it. */
export class ErrorBoundary extends Component<{ children: ReactNode; resetKey?: string }, { error: Error | null; key?: string }> {
  state: { error: Error | null; key?: string } = { error: null, key: this.props.resetKey };

  static getDerivedStateFromError(error: Error) {
    return { error };
  }

  static getDerivedStateFromProps(props: { resetKey?: string }, state: { error: Error | null; key?: string }) {
    if (props.resetKey !== state.key) return { error: null, key: props.resetKey };
    return null;
  }

  componentDidCatch(error: Error, info: ErrorInfo) {
    console.error("archmox UI error", error, info.componentStack);
  }

  render() {
    if (this.state.error) {
      return (
        <Alert color="red" title="This view crashed" m="sm" data-testid="view-crashed">
          <Stack gap="xs">
            <Code block>{this.state.error.message}</Code>
            <Button size="xs" variant="default" w={120} onClick={() => this.setState({ error: null })}>
              Try again
            </Button>
          </Stack>
        </Alert>
      );
    }
    return this.props.children;
  }
}
