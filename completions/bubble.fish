# Whether bubble's arguments before the token being completed are exactly $argv
function __bubble_args_are
    set -l args (commandline -xpc)[2..-1]
    test "$args" = "$argv"
end

# Whether the token being completed may be a launch option: no subcommand and
# no -- precede it
function __bubble_launch_option
    set -l args (commandline -xpc)[2..-1]
    not contains -- -- $args
    and not contains -- "$args[1]" grants ls attach stop
end

# Print the sessions that bubble ls lists, those of kind $argv[1] if given,
# described by their command
function __bubble_sessions
    command bubble ls 2>/dev/null | while read -l --delimiter \t id started kind network project cmd
        if test -z "$argv[1]" -o "$kind" = "$argv[1]"
            printf '%s\t%s\n' $id "$cmd"
        end
    end
end

# Complete the sandboxed command after --
function __bubble_command
    set -l args (commandline -xpc)[2..-1]
    set -l separator (contains -i -- -- $args)
    or return
    set -l tail $args[(math $separator + 1)..-1] (commandline -ct)
    if test (count $tail) -eq 1 -a -z "$tail[1]"
        printf '%s\n' claude codex agy gemini opencode pi hcom
    else
        complete -C (string join ' ' -- (string escape -- $tail))
    end
end

complete -c bubble -f
complete -c bubble -n __bubble_args_are -a grants -d "Edit this project's grants"
complete -c bubble -n __bubble_args_are -a ls -d 'List sessions'
complete -c bubble -n __bubble_args_are -a attach -d 'Attach to a session'
complete -c bubble -n __bubble_args_are -a stop -d 'End a session'
complete -c bubble -n '__bubble_args_are attach' -a '(__bubble_sessions session)'
complete -c bubble -n '__bubble_args_are stop' -a '(__bubble_sessions)'
complete -c bubble -n __bubble_launch_option -s r -r -F -d 'Mount read-only'
complete -c bubble -n __bubble_launch_option -s w -r -F -d 'Mount writable'
complete -c bubble -n __bubble_launch_option -l device -r -F -d 'Mount a device'
complete -c bubble -n __bubble_launch_option -l kvm -d 'Mount /dev/kvm'
complete -c bubble -n __bubble_launch_option -l docker -d "Host's Docker daemon (unconfined)"
complete -c bubble -n __bubble_launch_option -l env -x -a '(set -xn)' -d 'Pass an environment variable'
complete -c bubble -n __bubble_launch_option -l net -x -a 'internet host none' -d 'Network mode'
complete -c bubble -n __bubble_launch_option -l allow-net -x -d 'Reach a blocked IPv4 network'
complete -c bubble -n __bubble_launch_option -l host-port -x -d "Reach TCP ports on the host's loopback"
complete -c bubble -n __bubble_launch_option -l profile -x -d 'Configured profile'
complete -c bubble -n __bubble_launch_option -l no-cwd -d "Don't share the current project"
complete -c bubble -n __bubble_launch_option -l session -d 'Run in a detachable session'
complete -c bubble -n __bubble_launch_option -l no-session -d 'Run directly'
complete -c bubble -n __bubble_launch_option -l dry-run -d 'Print the commands'
complete -c bubble -n __bubble_launch_option -s h -l help -d 'Show help'
complete -c bubble -a '(__bubble_command)'
