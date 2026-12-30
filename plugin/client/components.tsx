import { useState, type ReactNode } from "react";
import { Pressable, Text, View } from "react-native";
import { Icon, TextInput } from "@getpaseo/plugin/client/ui";
import type { PluginScreenProps } from "@getpaseo/plugin/client";
export type Theme = PluginScreenProps["theme"];
export function Button({
  theme,
  label,
  accessibilityLabel,
  onPress,
  disabled = false,
  primary = false,
  danger = false,
  icon,
  quiet = false,
}: {
  theme: Theme;
  label: string;
  accessibilityLabel?: string;
  onPress(): void;
  disabled?: boolean;
  primary?: boolean;
  danger?: boolean;
  icon?: string;
  quiet?: boolean;
}) {
  return (
    <Pressable
      accessibilityRole="button"
      accessibilityLabel={accessibilityLabel}
      accessibilityState={{ disabled }}
      disabled={disabled}
      onPress={onPress}
      style={({ pressed }) => ({
        minHeight: 40,
        paddingHorizontal: quiet ? 9 : 14,
        paddingVertical: quiet ? 8 : 10,
        borderRadius: 8,
        flexDirection: "row",
        alignItems: "center",
        justifyContent: "center",
        gap: 7,
        backgroundColor: primary ? theme.colors.accent : quiet && !pressed ? "transparent" : theme.colors.surface2,
        borderWidth: 1,
        borderColor: primary || quiet ? "transparent" : theme.colors.border,
        opacity: disabled ? 0.4 : pressed ? 0.75 : 1,
      })}
    >
      {icon && (
        <Icon
          name={icon}
          size={16}
          color={
            primary
              ? theme.colors.accentForeground
              : danger
                ? theme.colors.statusDanger
                : theme.colors.foreground
          }
        />
      )}
      <Text
        style={{
          fontSize: quiet ? 13 : 14,
          fontWeight: "600",
          color: primary
            ? theme.colors.accentForeground
            : danger
              ? theme.colors.statusDanger
              : theme.colors.foreground,
        }}
      >
        {label}
      </Text>
    </Pressable>
  );
}
export function Field({
  theme,
  label,
  value,
  onChange,
  placeholder,
  hint,
  help,
  error,
  disabled = false,
  secret = false,
}: {
  theme: Theme;
  label: string;
  value: string;
  onChange(value: string): void;
  placeholder?: string;
  hint?: string;
  help?: ReactNode;
  /** A problem with the value: replaces the hint, in the danger colour. */
  error?: string;
  disabled?: boolean;
  secret?: boolean;
}) {
  const [focus, setFocus] = useState(false);
  const [helpOpen, setHelpOpen] = useState(false);
  return (
    <View style={{ gap: 7 }}>
      <View style={{ flexDirection: "row", alignItems: "center", gap: 4 }}>
        <Text style={{ fontSize: 14, fontWeight: "500", color: theme.colors.foreground }}>{label}</Text>
        {help && (
          <Pressable
            accessibilityRole="button"
            accessibilityLabel={`Help for ${label}`}
            aria-expanded={helpOpen}
            onPress={() => setHelpOpen(!helpOpen)}
            style={{ width: 44, minHeight: 44, alignItems: "center", justifyContent: "center" }}
          >
            <Icon name="Info" size={15} color={theme.colors.foregroundMuted} />
          </Pressable>
        )}
      </View>
      {helpOpen && help}
      <TextInput
        accessibilityLabel={label}
        value={value}
        onChangeText={onChange}
        editable={!disabled}
        secureTextEntry={secret}
        placeholder={placeholder}
        placeholderTextColor={theme.colors.foregroundMuted}
        autoCapitalize="none"
        autoCorrect={false}
        onFocus={() => setFocus(true)}
        onBlur={() => setFocus(false)}
        style={{
          fontSize: 15,
          color: theme.colors.foreground,
          backgroundColor: theme.colors.surface0,
          borderWidth: 1,
          borderColor: error ? theme.colors.statusDanger : focus ? theme.colors.accent : theme.colors.border,
          borderRadius: 8,
          paddingHorizontal: 12,
          paddingVertical: 11,
          minHeight: 44,
          opacity: disabled ? 0.6 : 1,
        }}
      />
      {(error || hint) && (
        <Text
          accessibilityRole={error ? "alert" : undefined}
          style={{
            fontSize: 14,
            lineHeight: 20,
            color: error ? theme.colors.statusDanger : theme.colors.foregroundMuted,
          }}
        >
          {error ?? hint}
        </Text>
      )}
    </View>
  );
}
export function Choice({
  theme,
  role = "checkbox",
  label,
  description,
  checked,
  onChange,
  disabled = false,
}: {
  theme: Theme;
  role?: "checkbox" | "radio";
  label: string;
  description?: string;
  checked: boolean;
  onChange(value: boolean): void;
  disabled?: boolean;
}) {
  return (
    <Pressable
      accessibilityRole={role}
      accessibilityLabel={label}
      accessibilityState={{ checked, disabled }}
      disabled={disabled}
      onPress={() => onChange(!checked)}
      style={({ pressed }) => ({
        flexDirection: "row",
        gap: 11,
        paddingVertical: 10,
        alignItems: "flex-start",
        opacity: disabled ? 0.45 : pressed ? 0.75 : 1,
      })}
    >
      <View
        style={{
          width: 20,
          height: 20,
          borderRadius: 5,
          borderWidth: 1,
          borderColor: checked ? theme.colors.accent : theme.colors.border,
          backgroundColor: checked
            ? theme.colors.accent
            : theme.colors.surface0,
          alignItems: "center",
          justifyContent: "center",
          marginTop: 1,
        }}
      >
        {checked && (
          <Icon name="Check" size={14} color={theme.colors.accentForeground} />
        )}
      </View>
      <View style={{ flex: 1, gap: 3 }}>
        <Text
          style={{
            fontSize: 15,
            lineHeight: 21,
            color: theme.colors.foreground,
            fontWeight: "500",
          }}
        >
          {label}
        </Text>
        {description && (
          <Text
            style={{
              fontSize: 14,
              lineHeight: 20,
              color: theme.colors.foregroundMuted,
            }}
          >
            {description}
          </Text>
        )}
      </View>
    </Pressable>
  );
}
export function Badge({
  theme,
  label,
  tone = "muted",
  palette,
  alignSelf = "flex-start",
}: {
  theme: Theme;
  label: string;
  tone?: "muted" | "success" | "warning" | "accent";
  palette?: { foreground: string; background: string };
  /** Use "center" when the badge sits in an alignItems:center row. */
  alignSelf?: "flex-start" | "center";
}) {
  const color = palette?.foreground ?? (
    tone === "success"
      ? theme.colors.statusSuccess
      : tone === "warning"
        ? theme.colors.statusWarning
        : tone === "accent" ? theme.colors.accent : theme.colors.foregroundMuted);
  return (
    <View
      style={{
        paddingHorizontal: 9,
        paddingVertical: 5,
        borderRadius: 6,
        backgroundColor: palette?.background ?? theme.colors.surface2,
        alignSelf,
      }}
    >
      <Text style={{ fontSize: 13, lineHeight: 17, color, fontWeight: "500" }}>
        {label}
      </Text>
    </View>
  );
}
export function Card({
  theme,
  title,
  icon,
  description,
  badge,
  headerControl,
  headerActions,
  grow = false,
  children,
}: {
  theme: Theme;
  title: string;
  icon: string;
  description?: string;
  badge?: ReactNode;
  headerControl?: ReactNode;
  headerActions?: ReactNode;
  grow?: boolean;
  children: ReactNode;
}) {
  return (
    <View
      style={{
        flex: grow ? 1 : undefined,
        flexShrink: 0,
        minWidth: 0,
        backgroundColor: theme.colors.surface1,
        borderWidth: 1,
        borderColor: theme.colors.border,
        borderRadius: 14,
        padding: 22,
        gap: 20,
      }}
    >
      <View style={{ flexDirection: "row", flexWrap: headerActions ? "wrap" : undefined, alignItems: "flex-start", gap: 12 }}>
        <View style={{ flexDirection: "row", flexGrow: 1, flexBasis: headerActions ? "auto" : 0,
          alignItems: headerActions ? "center" : "flex-start", flexWrap: headerControl ? "wrap" : undefined, minWidth: 0, gap: 12 }}>
          <View
            style={{
              height: 38,
              width: 38,
              borderRadius: 10,
              backgroundColor: theme.colors.surface2,
              alignItems: "center",
              justifyContent: "center",
            }}
          >
            <Icon name={icon} size={20} color={theme.colors.accent} />
          </View>
          <View style={{ flex: headerActions ? undefined : 1, gap: 4 }}>
            <Text role="heading"
              style={{
                fontSize: 18,
                lineHeight: 24,
                fontWeight: "600",
                color: theme.colors.foreground,
              }}
            >
              {title}
            </Text>
            {description && <Text
              style={{
                fontSize: 14,
                lineHeight: 21,
                color: theme.colors.foregroundMuted,
              }}
            >
              {description}
            </Text>}
          </View>
          {headerControl && <View style={{ minWidth: 0, maxWidth: "100%", flexShrink: 1 }}>{headerControl}</View>}
        </View>
        {badge}
        {headerActions && <View style={{ marginLeft: "auto", maxWidth: "100%", flexShrink: 1 }}>
          {headerActions}
        </View>}
      </View>
      {children}
    </View>
  );
}

export function DetailToggle({ theme, title, icon, summary, open, onPress }: {
  theme: Theme; title: string; icon: string; summary: string; open: boolean; onPress(): void;
}) {
  return (
    <Pressable accessibilityRole="button" accessibilityLabel={title} aria-expanded={open} onPress={onPress}
      style={{ flexDirection: "row", alignItems: "center", gap: 10, paddingVertical: 14, borderTopWidth: 1, borderColor: theme.colors.border }}>
      <Icon name={icon} size={17} color={theme.colors.foregroundMuted} />
      <Text style={{ color: theme.colors.foreground, fontWeight: "600", fontSize: 15 }}>{title}</Text>
      <Text style={{ flex: 1, color: theme.colors.foregroundMuted, fontSize: 13, textAlign: "right" }}>{summary}</Text>
      <Icon name={open ? "ChevronDown" : "ChevronRight"} size={16} color={theme.colors.foregroundMuted} />
    </Pressable>
  );
}
