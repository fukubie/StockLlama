const js = require("@eslint/js");
const globals = require("globals");

module.exports = [
  js.configs.recommended,
  {
    files: ["ui/**/*.js"],
    languageOptions: { sourceType: "script", globals: globals.browser },
  },
  {
    // The suite runs in Node, but its page.evaluate callbacks run in the browser.
    files: ["tests/**/*.cjs"],
    languageOptions: { globals: { ...globals.node, ...globals.browser } },
  },
];
