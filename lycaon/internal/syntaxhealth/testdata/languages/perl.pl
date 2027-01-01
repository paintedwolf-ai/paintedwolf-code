#!/usr/bin/perl
use strict; use warnings;
package Store;
sub new { my ($class, %args) = @_; return bless { rows => [], total => 3, %args }, $class; }
sub walk {
    my ($self, $limit, $apply) = @_; my ($a1, $b1) = (0, 1);
    foreach my $row (@{ $self->{rows} }) {
        if ($row->{x} == $a1 && $row->{y} != $b1
            && ($a1 < $limit || $b1 > 4)) {
            while ($a1 < 10 && $b1 > 0) { $a1 += $apply->($a1); $b1--; }
        } elsif (!defined $row->{y}) { next; } else { last; }
    }
    my @kept = map { $_->{x} * 2 } grep { $_->{x} > 1 } @{ $self->{rows} };
    for (my $i = 0; $i < 3; $i++) { next if $i == 1; }
    my %names = (a => 1, 'b' => 2); my $label = $a1 > 3 ? "many" : "few $names{a}";
    eval { die "no\n"; 1 } or do { $b1 = 2; };
    $label =~ s/(\w+)\s+/$1-/g unless $label =~ m{^x/};
    return wantarray ? @kept : scalar(@kept) . $label;
}
package main;
my $text = <<"END";
total: @{[ 1 + 2 ]}
END
print $text, join(', ', sort { $a <=> $b } (3, 1)), qw(a b), "\n";
